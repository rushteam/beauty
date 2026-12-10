package shelltool_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/llm/agent/agenttest"
	"github.com/rushteam/beauty/contrib/llm/agent/shelltool"
)

func TestPrefixPermissions(t *testing.T) {
	policy, err := shelltool.NewPolicy(shelltool.PolicyConfig{
		DefaultDeny: true,
		DenyList:    []string{`^git status prohibited`},
		PrefixRules: []shelltool.PrefixRule{
			{Prefix: []string{"git", "status"}, Decision: shelltool.PrefixAllow, Match: []string{"git 'status' --short"}, NotMatch: []string{"git status-extra"}},
			{Prefix: []string{"git", "status", "--porcelain"}, Decision: shelltool.PrefixPrompt},
			{Prefix: []string{"git", "push"}, Decision: shelltool.PrefixForbidden},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	tool := shelltool.New(shelltool.Config{Policy: policy})
	for command, want := range map[string]agent.Permission{
		"git 'status' --short":               agent.PermitAllow,
		"git status && git status --short":   agent.PermitAllow,
		"git status --porcelain":             agent.PermitAsk,
		"git status-extra":                   agent.PermitDeny,
		"git status prohibited":              agent.PermitDeny,
		"git status && git push \"$BRANCH\"": agent.PermitDeny,
		"git status && \u00a0git status":     agent.PermitDeny,
		"git status $(printf side-effect)":   agent.PermitDeny,
	} {
		args, _ := json.Marshal(map[string]string{"command": command})
		if got := tool.CallPermission(args); got != want {
			t.Errorf("%q: got permission %v, want %v", command, got, want)
		}
	}
}

func TestCommandPrefixApprovedForSession(t *testing.T) {
	ctx := agent.WithApprovalSession(context.Background(), "one")
	other := agent.WithApprovalSession(context.Background(), "two")
	tool := shelltool.New(shelltool.Config{})
	var ran []string
	tool.Call = func(_ context.Context, args json.RawMessage) (string, error) {
		ran = append(ran, string(args))
		return "ok", nil
	}
	turns := agenttest.NewResponseBuilder().
		AddToolCall("1", "shell", `{"command":"printf one"}`).
		NewTurn().AddToolCall("2", "shell", `{"command":"printf two"}`).
		NewTurn().AddToolCall("3", "shell", `{"command":"printf three && printf four"}`).
		NewTurn().AddText("done").
		NewTurn().AddToolCall("4", "shell", `{"command":"printf five"}`).Build()
	r := agenttest.NewRunner(turns, tool)

	out := agent.CollectOutcome(r.Run(ctx, llm.Request{}))
	if !out.IsPaused() || len(ran) != 0 {
		t.Fatalf("want original approval: %+v, ran %v", out, ran)
	}
	invalid := agent.CollectOutcome(r.Continue(other, out.RunID, []agent.Resolution{{ID: "1", Approved: true}}))
	if invalid.Err == nil || len(ran) != 0 {
		t.Fatalf("continued from another session: %+v, ran %v", invalid, ran)
	}
	out = agent.CollectOutcome(r.Continue(ctx, out.RunID, []agent.Resolution{{
		ID: "1", Approved: true, ForSession: true, CommandPrefix: []string{"printf"},
	}}))
	if !out.IsPaused() || len(out.Requirements) != 1 || out.Requirements[0].ID != "3" || len(ran) != 2 {
		t.Fatalf("grant should cover only literal commands: %+v, ran %v", out, ran)
	}
	out = agent.CollectOutcome(r.Continue(ctx, out.RunID, []agent.Resolution{{ID: "3"}}))
	if !out.IsDone() || len(ran) != 2 {
		t.Fatalf("rejected call ran: %+v, ran %v", out, ran)
	}
	out = agent.CollectOutcome(r.Run(other, llm.Request{}))
	if !out.IsPaused() || len(ran) != 2 {
		t.Fatalf("grant leaked across sessions: %+v, ran %v", out, ran)
	}
}
