package eval_test

import (
	"context"
	"errors"
	"testing"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/llm/agent/agenttest"
	"github.com/rushteam/beauty/contrib/llm/agent/eval"
)

func TestVerifyGrades(t *testing.T) {
	for _, tc := range []struct {
		name   string
		passAt int
		strict bool
		want   eval.Grade
	}{
		{"clean", 1, false, eval.Clean}, {"rework", 2, true, eval.Reworked},
		{"exhausted", 3, false, eval.Failed}, {"strict", 3, true, eval.Failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := llm.Usage{InputTokens: 10, OutputTokens: 4, CacheReadInputTokens: 2, CacheCreationInputTokens: 1}
			r := &llm.Response{Content: "draft", Usage: u}
			calls := 0
			v := &agent.VerifyLoop{Agent: agenttest.NewRunner([]agenttest.Turn{{Response: r}, {Response: r}}), MaxRounds: 2, Strict: tc.strict,
				Verify: func(context.Context, *llm.Response) (bool, string, error) {
					calls++
					return calls == tc.passAt, "feedback", nil
				}}
			var tr eval.Tracker
			out := agent.CollectOutcome(eval.Track(v.Run(t.Context(), llm.Request{}), &tr))
			expected := u
			if tc.passAt > 1 {
				expected = expected.Add(u)
			}
			if out.Usage != expected || out.Response == nil || out.Response.Usage != u || out.RunID == "" || out.Verification == nil || out.Verification.Round != min(2, tc.passAt) || out.Verification.Exhausted != (tc.passAt > 2) {
				t.Fatalf("out=%+v", out)
			}
			if tc.strict && tc.passAt > 2 {
				if !errors.Is(out.Err, agent.ErrVerificationFailed) {
					t.Fatal(out.Err)
				}
			} else if !out.IsDone() {
				t.Fatal(out.Err)
			}
			if g, ok := tr.Grade(); !ok || g != tc.want || tr.Reworks() != calls-1 {
				t.Fatalf("tracker=%+v", tr)
			}
			if g, ok := eval.GradeOutcome(out); !ok || g != tc.want {
				t.Fatalf("grade=%v", g)
			}
		})
	}
}

func TestVerifyResumeLastRound(t *testing.T) {
	tool := agent.MustTypedFunc("ask", "", func(context.Context, struct{}) (string, error) { return "ok", nil }, agent.WithToolPermission(agent.PermitAsk))
	r := agenttest.NewRunner(agenttest.NewResponseBuilder().AddText("one").NewTurn().AddToolCall("id", "ask", "{}").NewTurn().AddText("two").Build(), tool)
	v := &agent.VerifyLoop{Agent: r, MaxRounds: 2, Verify: func(context.Context, *llm.Response) (bool, string, error) { return false, "again", nil }}
	var tr eval.Tracker
	out := agent.CollectOutcome(eval.Track(v.Run(t.Context(), llm.Request{}), &tr))
	if !out.IsPaused() {
		t.Fatal(out)
	}
	if _, ok := tr.Grade(); ok {
		t.Fatal("premature grade")
	}
	resumed := &agent.VerifyLoop{Agent: r, Store: v.Store, Verify: v.Verify, MaxRounds: 2}
	next := agent.CollectOutcome(eval.Track(resumed.Continue(t.Context(), out.RunID, []agent.Resolution{{ID: out.Requirements[0].ID, Approved: true}}), &tr))
	if !next.IsDone() || next.Response == nil || next.Response.Content != "two" || !next.Verification.Exhausted {
		t.Fatal(next)
	}
	if g, ok := tr.Grade(); !ok || g != eval.Failed || tr.Reworks() != 1 {
		t.Fatal(tr)
	}
	if snap, err := v.Store.Load(t.Context(), out.RunID); err != nil || snap != nil {
		t.Fatal(snap, err)
	}
}
