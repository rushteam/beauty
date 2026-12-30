package eval_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/llm/agent/agenttest"
	"github.com/rushteam/beauty/contrib/llm/agent/eval"
)

func TestSuite(t *testing.T) {
	u := llm.Usage{InputTokens: 5}
	answer := &llm.Response{Content: "42", Usage: u}
	tool := agent.MustTypedFunc("lookup", "", func(context.Context, struct{}) (string, error) { return "42", nil })
	base := agenttest.NewRunner(agenttest.NewResponseBuilder().AddResponse(answer).NewTurn().AddText("wrong").Build())
	cand := agenttest.NewRunner(agenttest.NewResponseBuilder().AddToolCall("t", "lookup", "{}").NewTurn().AddResponse(answer).NewTurn().AddResponse(answer).Build(), tool)
	check := func(_ context.Context, r *llm.Response) error {
		if r.Content != "42" {
			return errors.New("wrong")
		}
		return nil
	}
	suite := eval.Suite{Baseline: base, Candidate: cand, Cases: []eval.Case{{Name: "lookup", WantTools: []string{"lookup"}, Check: check}, {Name: "simple", WantTools: []string{}, Check: check}}}
	report, err := suite.Run(t.Context())
	if err != nil || report.Baseline.SuccessRate() != 0 || report.Baseline.ToolAccuracy() != 0.5 || report.Candidate.ToolAccuracy() != 1 || report.Candidate.Clean != 2 || report.Candidate.ToolCalls != 1 || report.Candidate.Usage.InputTokens != 10 || report.Cases[1].Baseline.CheckErr == nil {
		t.Fatal(report, err)
	}
}

func TestSuiteCancellationAndIsolation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := llm.Request{Messages: []llm.Message{{Content: "before"}}}
	mock := func(_ context.Context, r llm.Request) {
		if r.Messages[0].Content != "before" {
			t.Fatal(r)
		}
		r.Messages[0].Content = "after"
	}
	turns := agenttest.NewResponseBuilder(mock).AddText("answer").Build()
	s := eval.Suite{Cases: []eval.Case{{Request: req}, {Request: req}}, Baseline: agenttest.NewRunner(turns), Candidate: agenttest.NewRunner(turns)}
	n := 0
	s.Evaluators = []eval.Evaluator{func(context.Context, eval.Case, eval.Sample) error {
		n++
		if n == 2 {
			cancel()
		}
		return errors.New("budget")
	}}
	r, err := s.Run(ctx)
	if !errors.Is(err, context.Canceled) || len(r.Cases) != 0 || req.Messages[0].Content != "before" {
		t.Fatal(r, err, req)
	}
}

func ExampleSuite() {
	makeAgent := func(text string) agent.Agent {
		return agenttest.NewRunner(agenttest.NewResponseBuilder().AddText(text).Build())
	}
	suite := eval.Suite{
		Cases: []eval.Case{{
			Name: "算术", Request: llm.Request{Messages: []llm.Message{{Role: llm.User, Content: "6*7"}}},
			WantTools: []string{},
			Check: func(_ context.Context, r *llm.Response) error {
				if r.Content != "42" {
					return errors.New("答案应为 42")
				}
				return nil
			},
		}},
		Baseline: makeAgent("40"), Candidate: makeAgent("42"),
	}
	report, err := suite.Run(context.Background())
	if err != nil {
		panic(err)
	}
	fmt.Println(report.Baseline.SuccessRate(), report.Candidate.SuccessRate())
	// Output: 0 1
}
