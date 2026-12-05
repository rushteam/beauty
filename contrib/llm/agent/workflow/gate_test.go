package workflow_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent/workflow"
)

func counterNode(id string, calls *[]string) workflow.NodeFunc {
	return func(_ context.Context, s *workflow.State) (string, error) {
		*calls = append(*calls, id)
		n, _ := workflow.GetTyped[int](s, "n")
		s.Set("n", n+1)
		return "", nil
	}
}

func TestCheckpointIsSnapshot(t *testing.T) {
	var calls []string
	wf, err := workflow.NewBuilder("snap").
		AddNode("a", counterNode("a", &calls)).AddNode("b", counterNode("b", &calls)).
		SetEntryPoint("a").AddEdge("a", "b").SetFinishPoint("b").Build()
	if err != nil {
		t.Fatal(err)
	}
	var afterA *workflow.Checkpoint
	eng := workflow.NewEngine(wf, workflow.WithCheckpointFunc(func(_ context.Context, cp *workflow.Checkpoint) error {
		if cp.CurrentNode == "a" {
			afterA = cp
		}
		return nil
	}))
	if _, err := eng.Run(context.Background(), llm.Request{Messages: []llm.Message{{Role: llm.User, Content: "hi"}}}); err != nil {
		t.Fatal(err)
	}
	if n, _ := workflow.GetTyped[int](afterA.State, "n"); n != 1 {
		t.Fatalf("检查点应停留在 a 之后的状态, n = %d", n)
	}

	// 同一检查点可重复恢复,互不影响。
	for range 2 {
		if _, err := workflow.NewEngine(wf).Resume(context.Background(), afterA); err != nil {
			t.Fatal(err)
		}
	}
	if n, _ := workflow.GetTyped[int](afterA.State, "n"); n != 1 {
		t.Fatalf("Resume 不应修改检查点, n = %d", n)
	}
}

func TestCheckpointJSONResumeAcrossProcess(t *testing.T) {
	var calls []string
	build := func() *workflow.Workflow {
		wf, err := workflow.NewBuilder("json").
			AddNode("a", counterNode("a", &calls)).
			AddNode("b", func(_ context.Context, s *workflow.State) (string, error) {
				calls = append(calls, "b")
				n, ok := workflow.GetTyped[int](s, "n")
				if !ok || n != 1 {
					return "", errors.New("恢复后的 n 应为 1")
				}
				msgs := s.Messages()
				if len(msgs) != 1 || msgs[0].Content != "hi" || msgs[0].Source != llm.SourceUser {
					return "", errors.New("恢复后的消息不对")
				}
				s.SetOutput(&llm.Response{Content: "done"})
				return "", nil
			}).
			SetEntryPoint("a").AddEdge("a", "b").SetFinishPoint("b").Build()
		if err != nil {
			t.Fatal(err)
		}
		return wf
	}

	var saved []byte
	eng := workflow.NewEngine(build(), workflow.WithCheckpointFunc(func(_ context.Context, cp *workflow.Checkpoint) error {
		if cp.CurrentNode != "a" {
			return nil
		}
		b, err := json.Marshal(cp)
		saved = b
		return err
	}))
	in := llm.Request{Messages: []llm.Message{{Role: llm.User, Content: "hi", Source: llm.SourceUser}}}
	if _, err := eng.Run(context.Background(), in); err != nil {
		t.Fatal(err)
	}

	calls = nil
	var cp workflow.Checkpoint
	if err := json.Unmarshal(saved, &cp); err != nil {
		t.Fatal(err)
	}
	out, err := workflow.NewEngine(build()).Resume(context.Background(), &cp)
	if err != nil {
		t.Fatal(err)
	}
	if out.Content != "done" || !slices.Equal(calls, []string{"b"}) {
		t.Fatalf("out=%v calls=%v", out, calls)
	}
}

func approvalFlow(t *testing.T, calls *[]string) *workflow.Workflow {
	t.Helper()
	wf, err := workflow.NewBuilder("approval").
		AddNode("draft", func(_ context.Context, s *workflow.State) (string, error) {
			*calls = append(*calls, "draft")
			v := "v1"
			if f, ok := s.LastFailure(); ok {
				v = "v2:" + f.Err.Error()
			}
			s.Set("draft", v)
			return "", nil
		}).
		AddNode("review", workflow.ApprovalNode("请审核草稿", func(s *workflow.State) any {
			v, _ := workflow.GetTyped[string](s, "draft")
			return v
		}), workflow.WithReworkTo("draft")).
		AddNode("publish", func(_ context.Context, s *workflow.State) (string, error) {
			*calls = append(*calls, "publish")
			v, _ := workflow.GetTyped[string](s, "draft")
			s.SetOutput(&llm.Response{Content: v})
			return "", nil
		}).
		SetEntryPoint("draft").AddEdge("draft", "review").AddEdge("review", "publish").SetFinishPoint("publish").
		Build()
	if err != nil {
		t.Fatal(err)
	}
	return wf
}

func pausedAt(t *testing.T, err error, node workflow.NodeID) *workflow.Checkpoint {
	t.Helper()
	ie, ok := errors.AsType[*workflow.InterruptError](err)
	if !ok {
		t.Fatalf("应停在关口, err = %v", err)
	}
	if ie.Interrupt.Node != node || ie.Checkpoint == nil || ie.Checkpoint.Interrupt == nil {
		t.Fatalf("interrupt = %+v", ie)
	}
	// 走一遍 JSON,模拟审批发生在另一个进程。
	b, err := json.Marshal(ie.Checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	var cp workflow.Checkpoint
	if err := json.Unmarshal(b, &cp); err != nil {
		t.Fatal(err)
	}
	return &cp
}

func TestApprovalGate(t *testing.T) {
	var calls []string
	wf := approvalFlow(t, &calls)
	ctx := context.Background()

	_, err := workflow.NewEngine(wf).Run(ctx, llm.Request{})
	cp := pausedAt(t, err, "review")
	if string(cp.Interrupt.Data) != `"v1"` || cp.Interrupt.Prompt != "请审核草稿" {
		t.Fatalf("interrupt = %+v", cp.Interrupt)
	}

	if _, err := workflow.NewEngine(wf).Resume(ctx, cp); !errors.Is(err, workflow.ErrAnswerRequired) {
		t.Fatalf("缺少答复应报错: %v", err)
	}

	// 驳回 → 打回 draft 返工 → 再次停在关口(上一轮答复已消费)。
	_, err = workflow.NewEngine(wf).Resume(ctx, cp, workflow.WithAnswer(workflow.Answer{Comment: "太短"}))
	cp = pausedAt(t, err, "review")
	if !strings.Contains(string(cp.Interrupt.Data), "太短") {
		t.Fatalf("返工应带上驳回意见, data = %s", cp.Interrupt.Data)
	}

	out, err := workflow.NewEngine(wf).Resume(ctx, cp, workflow.WithAnswer(workflow.Answer{Approved: true}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.Content, "v2:") || !slices.Equal(calls, []string{"draft", "draft", "publish"}) {
		t.Fatalf("out=%q calls=%v", out.Content, calls)
	}
	if cp.Visits["review"] != 1 {
		t.Fatalf("暂停不应计入执行轮数, visits = %v", cp.Visits)
	}
}

func TestAwaitInFanOutFails(t *testing.T) {
	gate := func(ctx context.Context, s *workflow.State) (string, error) {
		_, err := workflow.Await(ctx, s, "ok?", nil)
		return "", err
	}
	noop := func(context.Context, *workflow.State) (string, error) { return "", nil }
	wf, err := workflow.NewBuilder("fan").
		AddNode("start", noop).AddNode("x", gate).AddNode("y", noop).AddNode("join", noop).
		SetEntryPoint("start").AddFanOut("start", "x", "y").AddFanIn([]workflow.NodeID{"x", "y"}, "join").SetFinishPoint("join").
		Build()
	if err != nil {
		t.Fatal(err)
	}
	_, err = workflow.NewEngine(wf).Run(context.Background(), llm.Request{})
	if err == nil || !strings.Contains(err.Error(), "cannot await") {
		t.Fatalf("扇出分支不能等待人工答复: %v", err)
	}
	if _, ok := errors.AsType[*workflow.InterruptError](err); ok {
		t.Fatal("扇出中的等待不应表现为可恢复的暂停")
	}
}
