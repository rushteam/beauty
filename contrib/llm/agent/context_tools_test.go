package agent_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/llm/agent/agenttest"
)

// Continue 应挂回 ContextProvider 注入的工具,且同进程保留闭包状态。
func TestContinueKeepsContextTools(t *testing.T) {
	var invokes int
	var stamp string
	cp := agent.ContextProviderFunc(func(context.Context, *llm.Request) ([]llm.Message, []agent.Tool, error) {
		invokes++
		id := invokes
		return nil, []agent.Tool{agent.Func("ctx_mark", "打标", json.RawMessage(`{"type":"object"}`),
			func(context.Context, json.RawMessage) (string, error) {
				stamp = fmt.Sprintf("from-invoke-%d", id)
				return stamp, nil
			})}, nil
	})

	ask := agent.Tool{
		Def:        llm.ToolDef{Name: "ask"},
		Call:       func(context.Context, json.RawMessage) (string, error) { return "ok", nil },
		Permission: agent.PermitAsk,
	}
	turns := agenttest.NewResponseBuilder().
		AddToolCall("c1", "ask", `{}`).
		NewTurn().AddToolCall("c2", "ctx_mark", `{}`).
		NewTurn().AddText("done").Build()
	r := agenttest.NewRunner(turns, ask)
	r.ContextProvs = []agent.ContextProvider{cp}
	ctx := context.Background()

	out := agent.CollectOutcome(r.Run(ctx, llm.Request{Model: "m", Messages: []llm.Message{{Role: llm.User, Content: "go"}}}))
	if !out.IsPaused() || invokes != 1 {
		t.Fatalf("应暂停且只 Invoking 一次: status=%s invokes=%d", out.Status, invokes)
	}
	out = agent.CollectOutcome(r.Continue(ctx, out.RunID, []agent.Resolution{{ID: out.Requirements[0].ID, Approved: true}}))
	resp, err := out.Final()
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "done" || stamp != "from-invoke-1" || invokes != 1 {
		t.Fatalf("应复用首次注入的工具闭包: stamp=%q invokes=%d resp=%v", stamp, invokes, resp)
	}
}
