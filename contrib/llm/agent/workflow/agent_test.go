package workflow_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/llm/agent/workflow"
)

func TestAsAgentPauseContinue(t *testing.T) {
	var calls []string
	a := workflow.NewEngine(approvalFlow(t, &calls)).AsAgent("publisher", "起草并发布")
	ctx := context.Background()

	out := agent.CollectOutcome(a.Run(ctx, llm.Request{}))
	if !out.IsPaused() || len(out.Requirements) != 1 {
		t.Fatalf("status = %s reqs = %v", out.Status, out.Requirements)
	}
	req := out.Requirements[0]
	var gate workflow.GateRequest
	if err := json.Unmarshal(req.ToolCall.Arguments, &gate); err != nil {
		t.Fatal(err)
	}
	if req.ToolCall.Name != workflow.GateToolName || gate.Node != "review" || string(gate.Data) != `"v1"` {
		t.Fatalf("requirement = %+v gate = %+v", req, gate)
	}

	if bad := agent.CollectOutcome(a.Continue(ctx, out.RunID, nil)); bad.Status != agent.StatusError {
		t.Fatalf("缺少决议应报错, got %s", bad.Status)
	}

	// 驳回:关口没有配置返工时直接失败;本流程配置了返工,应再次暂停。
	out = agent.CollectOutcome(a.Continue(ctx, out.RunID, []agent.Resolution{{ID: req.ID, Reason: "太短"}}))
	if !out.IsPaused() || out.Requirements[0].ID == req.ID {
		t.Fatalf("驳回后应带新的关口 ID 再次暂停: %s %v", out.Status, out.Requirements)
	}

	out = agent.CollectOutcome(a.Continue(ctx, out.RunID, []agent.Resolution{{ID: out.Requirements[0].ID, Approved: true}}))
	resp, err := out.Final()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(resp.Content, "v2:") {
		t.Fatalf("content = %q", resp.Content)
	}
}

func TestAsAgentInChain(t *testing.T) {
	var calls []string
	wf := workflow.NewEngine(chain(t, "v1", &calls)).AsAgent("wf", "")
	echo := workflow.NewEngine(single(t, func(_ context.Context, s *workflow.State) (string, error) {
		msgs := s.Messages()
		s.SetOutput(&llm.Response{Content: "seen:" + msgs[len(msgs)-1].Content})
		return "", nil
	})).AsAgent("echo", "")

	c := &agent.Chain{Steps: []agent.ChainStep{{Name: "wf", Agent: wf}, {Name: "echo", Agent: echo}}}
	resp, err := agent.CollectOutcome(c.Run(context.Background(), llm.Request{Messages: []llm.Message{{Role: llm.User, Content: "hi"}}})).Final()
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "seen:workflow completed" || !slices.Equal(calls, []string{"a", "b", "c"}) {
		t.Fatalf("content = %q calls = %v", resp.Content, calls)
	}
}

func TestAsAgentPausesInsideChain(t *testing.T) {
	var calls []string
	wf := workflow.NewEngine(approvalFlow(t, &calls)).AsAgent("publisher", "")
	c := &agent.Chain{Steps: []agent.ChainStep{{Name: "publish", Agent: wf}}}
	ctx := context.Background()

	out := agent.CollectOutcome(c.Run(ctx, llm.Request{}))
	if !out.IsPaused() || len(out.Requirements) != 1 {
		t.Fatalf("Chain 应透传工作流关口: %s %v", out.Status, out.Requirements)
	}
	out = agent.CollectOutcome(c.Continue(ctx, out.RunID, []agent.Resolution{{ID: out.Requirements[0].ID, Approved: true}}))
	resp, err := out.Final()
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "v1" {
		t.Fatalf("content = %q", resp.Content)
	}
}

func TestSubworkflowBubblesGates(t *testing.T) {
	gate := func(name string) workflow.NodeFunc {
		return func(ctx context.Context, s *workflow.State) (string, error) {
			ans, err := workflow.Await(ctx, s, name+"?", nil)
			if err != nil {
				return "", err
			}
			if !ans.Approved {
				return "", workflow.ErrRejected
			}
			s.Set(name, ans.Comment)
			return "", nil
		}
	}
	subWF, err := workflow.NewBuilder("legal").
		AddNode("first", gate("first")).AddNode("second", gate("second")).
		AddNode("done", func(_ context.Context, s *workflow.State) (string, error) {
			a, _ := workflow.GetTyped[string](s, "first")
			b, _ := workflow.GetTyped[string](s, "second")
			s.SetOutput(&llm.Response{Content: a + "+" + b})
			return "", nil
		}).
		SetEntryPoint("first").AddEdge("first", "second").AddEdge("second", "done").SetFinishPoint("done").
		Build()
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	parentWF, err := workflow.NewBuilder("order").
		AddNode("prepare", func(context.Context, *workflow.State) (string, error) {
			calls = append(calls, "prepare")
			return "", nil
		}).
		AddNode("legal", workflow.SubworkflowNode(workflow.NewEngine(subWF))).
		AddNode("ship", func(_ context.Context, s *workflow.State) (string, error) {
			calls = append(calls, "ship:"+s.Output().Content)
			return "", nil
		}).
		SetEntryPoint("prepare").AddEdge("prepare", "legal").AddEdge("legal", "ship").SetFinishPoint("ship").
		Build()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	_, err = workflow.NewEngine(parentWF).Run(ctx, llm.Request{})
	cp := pausedAt(t, err, "legal")
	if cp.Interrupt.Prompt != "first?" || !slices.Equal(cp.Interrupt.Path, []workflow.NodeID{"legal", "first"}) {
		t.Fatalf("interrupt = %+v", cp.Interrupt)
	}

	// 每次恢复都用 JSON 往返后的检查点和新引擎,模拟跨进程。
	_, err = workflow.NewEngine(parentWF).Resume(ctx, cp, workflow.WithAnswer(workflow.Answer{Approved: true, Comment: "A"}))
	cp = pausedAt(t, err, "legal")
	if cp.Interrupt.Prompt != "second?" || !slices.Equal(cp.Interrupt.Path, []workflow.NodeID{"legal", "second"}) {
		t.Fatalf("第二道子关口应继续冒泡: %+v", cp.Interrupt)
	}

	if _, err := workflow.NewEngine(parentWF).Resume(ctx, cp, workflow.WithAnswer(workflow.Answer{Approved: true, Comment: "B"})); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(calls, []string{"prepare", "ship:A+B"}) {
		t.Fatalf("calls = %v", calls)
	}
}

func TestSubworkflowRejectFails(t *testing.T) {
	sub := workflow.NewEngine(single(t, workflow.ApprovalNode("ok?", nil)))
	parent := single(t, workflow.SubworkflowNode(sub))
	_, err := workflow.NewEngine(parent).Run(context.Background(), llm.Request{})
	cp := pausedAt(t, err, "n")
	_, err = workflow.NewEngine(parent).Resume(context.Background(), cp, workflow.WithAnswer(workflow.Answer{Comment: "no"}))
	if !errors.Is(err, workflow.ErrRejected) {
		t.Fatalf("子流程驳回应让父节点失败: %v", err)
	}
}

func TestAsAgentResolutionData(t *testing.T) {
	var got workflow.Answer
	wf, err := workflow.NewBuilder("data").
		AddNode("gate", func(ctx context.Context, s *workflow.State) (string, error) {
			ans, err := workflow.Await(ctx, s, "改一下", map[string]string{"draft": "v1"})
			if err != nil {
				return "", err
			}
			got = ans
			s.SetOutput(&llm.Response{Content: string(ans.Data)})
			return "", nil
		}).
		SetEntryPoint("gate").SetFinishPoint("gate").Build()
	if err != nil {
		t.Fatal(err)
	}
	a := workflow.NewEngine(wf).AsAgent("editor", "")
	ctx := context.Background()
	out := agent.CollectOutcome(a.Run(ctx, llm.Request{}))
	if !out.IsPaused() {
		t.Fatalf("status = %s", out.Status)
	}
	out = agent.CollectOutcome(a.Continue(ctx, out.RunID, []agent.Resolution{{
		ID: out.Requirements[0].ID, Approved: true, Data: json.RawMessage(`{"draft":"v2"}`),
	}}))
	resp, err := out.Final()
	if err != nil {
		t.Fatal(err)
	}
	if !got.Approved || string(got.Data) != `{"draft":"v2"}` || resp.Content != `{"draft":"v2"}` {
		t.Fatalf("got=%+v resp=%v", got, resp)
	}
}
