package agent_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
)

// 最后一步暂停、Continue 完成后,链的结果应是该步的输出,而不是 nil。
func TestChain_LastStepPauseKeepsFinalResponse(t *testing.T) {
	ask := agent.Tool{
		Def:        llm.ToolDef{Name: "ask"},
		Call:       func(context.Context, json.RawMessage) (string, error) { return "ok", nil },
		Permission: agent.PermitAsk,
	}
	fc := &fakeClient{steps: []*llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "ask"}}},
		{Content: "final"},
	}}
	c := &agent.Chain{Steps: []agent.ChainStep{{Name: "only", Runner: &agent.Runner{Client: fc, Tools: []agent.Tool{ask}}}}}
	ctx := context.Background()

	out := agent.CollectOutcome(c.Run(ctx, llm.Request{Model: "m"}))
	if !out.IsPaused() {
		t.Fatalf("status = %s", out.Status)
	}
	out = agent.CollectOutcome(c.Continue(ctx, out.RunID, []agent.Resolution{{ID: out.Requirements[0].ID, Approved: true}}))
	resp, err := out.Final()
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.Content != "final" {
		t.Fatalf("resp = %+v", resp)
	}
}
