package workflow_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/llm/agent/workflow"
)

func flaky(failures int, err error) (workflow.NodeFunc, *int) {
	calls := new(int)
	return func(context.Context, *workflow.State) (string, error) {
		*calls++
		if *calls <= failures {
			return "", err
		}
		return "", nil
	}, calls
}

func single(t *testing.T, fn workflow.NodeFunc, opts ...workflow.NodeOption) *workflow.Workflow {
	t.Helper()
	wf, err := workflow.NewBuilder("single").AddNode("n", fn, opts...).SetEntryPoint("n").SetFinishPoint("n").Build()
	if err != nil {
		t.Fatal(err)
	}
	return wf
}

func TestRetry(t *testing.T) {
	fn, calls := flaky(2, errors.New("transient"))
	if _, err := workflow.NewEngine(single(t, fn, workflow.WithRetry(2, 0))).Run(context.Background(), llm.Request{}); err != nil {
		t.Fatalf("重试 2 次应成功: %v", err)
	}
	if *calls != 3 {
		t.Fatalf("calls = %d", *calls)
	}

	fn, _ = flaky(2, errors.New("transient"))
	if _, err := workflow.NewEngine(single(t, fn, workflow.WithRetry(1, 0))).Run(context.Background(), llm.Request{}); err == nil {
		t.Fatal("重试次数不足应失败")
	}
}

func TestRetryIf(t *testing.T) {
	permanent := errors.New("permanent")
	fn, calls := flaky(5, permanent)
	wf := single(t, fn, workflow.WithRetry(3, 0), workflow.WithRetryIf(func(err error) bool { return !errors.Is(err, permanent) }))
	_, err := workflow.NewEngine(wf).Run(context.Background(), llm.Request{})
	if !errors.Is(err, permanent) || *calls != 1 {
		t.Fatalf("不可重试错误不应重试: calls=%d err=%v", *calls, err)
	}
}

// implement → review → done;review 第一次不通过,打回 implement 返工。
func TestReworkCarriesFeedback(t *testing.T) {
	var feedback []string
	implement := func(_ context.Context, s *workflow.State) (string, error) {
		if f, ok := s.LastFailure(); ok {
			feedback = append(feedback, f.Err.Error())
			s.Set("tests", true)
		}
		return "", nil
	}
	reviews := 0
	review := func(_ context.Context, s *workflow.State) (string, error) {
		reviews++
		if ok, _ := workflow.GetTyped[bool](s, "tests"); !ok {
			return "", errors.New("缺少测试")
		}
		return "", nil
	}
	wf, err := workflow.NewBuilder("delivery").
		AddNode("implement", implement).
		AddNode("review", review, workflow.WithReworkTo("implement")).
		SetEntryPoint("implement").AddEdge("implement", "review").SetFinishPoint("review").
		Build()
	if err != nil {
		t.Fatal(err)
	}

	var trail []string
	var lastState *workflow.State
	eng := workflow.NewEngine(wf, workflow.WithCheckpointFunc(func(_ context.Context, cp *workflow.Checkpoint) error {
		lastState = cp.State
		return nil
	}))
	for ev, err := range eng.RunIter(context.Background(), llm.Request{}) {
		if err != nil {
			t.Fatal(err)
		}
		if ev.Type == agent.EventStep {
			trail = append(trail, ev.AgentName+":"+ev.Result)
		}
	}
	if got := strings.Join(trail, ","); got != "implement:,review:rework,implement:,review:" {
		t.Fatalf("trail = %s", got)
	}
	if !slices.Equal(feedback, []string{"缺少测试"}) || reviews != 2 {
		t.Fatalf("feedback=%v reviews=%d", feedback, reviews)
	}
	if _, ok := lastState.LastFailure(); ok {
		t.Fatal("review 重新通过后应清除失败记录")
	}
}

func TestMaxVisitsBoundsRework(t *testing.T) {
	wf, err := workflow.NewBuilder("loop").
		AddNode("implement", func(context.Context, *workflow.State) (string, error) { return "", nil }, workflow.WithMaxVisits(3)).
		AddNode("review", func(context.Context, *workflow.State) (string, error) { return "", errors.New("no") }, workflow.WithReworkTo("implement")).
		SetEntryPoint("implement").AddEdge("implement", "review").SetFinishPoint("review").
		Build()
	if err != nil {
		t.Fatal(err)
	}
	_, err = workflow.NewEngine(wf, workflow.WithMaxSteps(100)).Run(context.Background(), llm.Request{})
	if !errors.Is(err, workflow.ErrVisitLimit) {
		t.Fatalf("want ErrVisitLimit, got %v", err)
	}
}

func TestBuildValidatesPolicy(t *testing.T) {
	noop := func(context.Context, *workflow.State) (string, error) { return "", nil }
	_, err := workflow.NewBuilder("x").AddNode("a", noop, workflow.WithReworkTo("ghost")).SetEntryPoint("a").Build()
	if err == nil || !strings.Contains(err.Error(), "ghost") {
		t.Fatalf("未知返工目标应报错: %v", err)
	}
	_, err = workflow.NewBuilder("x").
		AddNode("a", noop).AddNode("b", noop, workflow.WithReworkTo("a")).AddNode("c", noop).
		SetEntryPoint("a").AddFanOut("a", "b", "c").
		Build()
	if err == nil || !strings.Contains(err.Error(), "fan-out") {
		t.Fatalf("扇出分支不允许返工: %v", err)
	}
	_, err = workflow.NewBuilder("x").AddNode("a", noop, workflow.WithRetry(-1, 0)).SetEntryPoint("a").Build()
	if err == nil {
		t.Fatal("负数策略应报错")
	}
}

func chain(t *testing.T, version string, calls *[]string) *workflow.Workflow {
	t.Helper()
	node := func(id string) workflow.NodeFunc {
		return func(context.Context, *workflow.State) (string, error) {
			*calls = append(*calls, id)
			return "", nil
		}
	}
	wf, err := workflow.NewBuilder("chain").
		AddNode("a", node("a")).AddNode("b", node("b"), workflow.WithVersion(version)).AddNode("c", node("c")).
		SetEntryPoint("a").AddEdge("a", "b").AddEdge("b", "c").SetFinishPoint("c").
		Build()
	if err != nil {
		t.Fatal(err)
	}
	return wf
}

func TestFingerprint(t *testing.T) {
	var calls []string
	v1, v1again, v2 := chain(t, "v1", &calls), chain(t, "v1", &calls), chain(t, "v2", &calls)
	if v1.Fingerprint() == "" || v1.Fingerprint() != v1again.Fingerprint() {
		t.Fatal("相同定义指纹应稳定")
	}
	if v1.Fingerprint() == v2.Fingerprint() {
		t.Fatal("节点版本变化应改变指纹")
	}
}

func TestResumeFromCheckpoint(t *testing.T) {
	var calls []string
	wf := chain(t, "v1", &calls)
	var afterA *workflow.Checkpoint
	eng := workflow.NewEngine(wf, workflow.WithCheckpointFunc(func(_ context.Context, cp *workflow.Checkpoint) error {
		if cp.CurrentNode == "a" {
			afterA = cp
		}
		return nil
	}))
	if _, err := eng.Run(context.Background(), llm.Request{}); err != nil {
		t.Fatal(err)
	}
	if afterA == nil || afterA.Fingerprint != wf.Fingerprint() || afterA.Visits["a"] != 1 {
		t.Fatalf("checkpoint = %+v", afterA)
	}

	calls = nil
	if _, err := workflow.NewEngine(wf).Resume(context.Background(), afterA); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(calls, []string{"b", "c"}) {
		t.Fatalf("应从 a 之后继续, calls = %v", calls)
	}

	calls = nil
	_, err := workflow.NewEngine(chain(t, "v2", &calls)).Resume(context.Background(), afterA)
	if !errors.Is(err, workflow.ErrDefinitionChanged) || len(calls) != 0 {
		t.Fatalf("定义变化后应拒绝恢复: calls=%v err=%v", calls, err)
	}
}

func TestFinishExactlyAtMaxSteps(t *testing.T) {
	var calls []string
	if _, err := workflow.NewEngine(chain(t, "v1", &calls), workflow.WithMaxSteps(3)).Run(context.Background(), llm.Request{}); err != nil {
		t.Fatalf("恰好用满步数应成功: %v", err)
	}
}
