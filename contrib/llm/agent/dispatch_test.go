package agent_test

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/llm/agent/agenttest"
)

type taskClient struct{ active, peak, calls atomic.Int32 }

func (c *taskClient) Stream(context.Context, llm.Request) iter.Seq2[llm.Chunk, error] {
	return unusedStream()
}
func (c *taskClient) Generate(_ context.Context, r llm.Request) (*llm.Response, error) {
	c.calls.Add(1)
	n := c.active.Add(1)
	defer c.active.Add(-1)
	for prev := c.peak.Load(); n > prev && !c.peak.CompareAndSwap(prev, n); prev = c.peak.Load() {
	}
	time.Sleep(time.Millisecond)
	if len(r.Messages) != 1 {
		return nil, errors.New("unexpected history")
	}
	return &llm.Response{Content: r.Messages[0].Content, Usage: llm.Usage{InputTokens: 5}}, nil
}

func TestOrchestratorBounds(t *testing.T) {
	client := &taskClient{}
	tasks := []agent.Task{{Worker: "doc", Input: "one"}, {Worker: "doc", Input: "two"}, {Worker: "doc", Input: "three"}}
	o := &agent.Orchestrator{
		Workers: map[string]agent.Agent{"doc": &agent.Runner{Client: client}}, MaxParallel: 2, MaxTasks: 2,
		Plan: func(context.Context, llm.Request) ([]agent.Task, error) { return tasks, nil },
	}
	run := func() agent.RunOutcome { return agent.CollectOutcome(o.Run(t.Context(), llm.Request{})) }
	if run().Err == nil {
		t.Fatal("over limit")
	}
	o.MaxTasks = 3
	tasks[2].Worker = "unknown"
	if run().Err == nil || client.calls.Load() != 0 {
		t.Fatal("partially executed invalid plan")
	}
	tasks[2].Worker = "doc"
	out := run()
	if !out.IsDone() || out.Response.Content != "one\n\ntwo\n\nthree" || client.peak.Load() > 2 || out.Usage.InputTokens != 15 {
		t.Fatal(out, client.peak.Load())
	}
	o.Workers["doc"] = &agent.Runner{Client: errClient{}}
	if run().Err == nil {
		t.Fatal("worker errors ignored")
	}
}

func TestRouterOrchestratorApproval(t *testing.T) {
	var calls [2]atomic.Int32
	workers := map[string]agent.Agent{}
	for i := range 2 {
		tool := agent.MustTypedFunc("ask", "", func(context.Context, struct{}) (string, error) { calls[i].Add(1); return "ok", nil }, agent.WithToolPermission(agent.PermitAsk))
		workers[fmt.Sprint(i)] = agenttest.NewRunner(agenttest.NewResponseBuilder().AddToolCall("same", "ask", "{}").NewTurn().AddText(fmt.Sprint(i)).Build(), tool)
	}
	plans, routes := 0, 0
	o := &agent.Orchestrator{Workers: workers, Plan: func(context.Context, llm.Request) ([]agent.Task, error) {
		plans++
		return []agent.Task{{Worker: "0", Input: "a"}, {Worker: "1", Input: "b"}}, nil
	}}
	r := &agent.Router{Route: func(context.Context, llm.Request) (string, error) { routes++; return "multi", nil }, Routes: map[string]agent.Agent{"multi": o}}
	out := agent.CollectOutcome(r.Run(t.Context(), llm.Request{}))
	if !out.IsPaused() || len(out.Requirements) != 2 || out.Requirements[0].ID == out.Requirements[1].ID {
		t.Fatal(out)
	}
	res := []agent.Resolution{{ID: out.Requirements[0].ID, Approved: true}, {ID: out.Requirements[1].ID, Approved: false}}
	if x := agent.CollectOutcome(r.Continue(t.Context(), out.RunID, res[:1])); x.Err == nil || calls[0].Load() != 0 {
		t.Fatal(x)
	}
	x := agent.CollectOutcome(r.Continue(t.Context(), out.RunID, res))
	if !x.IsDone() || x.Response.Content != "0\n\n1" || plans != 1 || routes != 1 || calls[0].Load() != 1 || calls[1].Load() != 0 {
		t.Fatal(x, plans, routes, calls[0].Load(), calls[1].Load())
	}
	if agent.CollectOutcome(r.Continue(t.Context(), out.RunID, res)).Err == nil {
		t.Fatal("duplicate resume")
	}
}

func TestRouterFallback(t *testing.T) {
	r := &agent.Router{Route: func(context.Context, llm.Request) (string, error) { return "other", nil }}
	if agent.CollectOutcome(r.Run(t.Context(), llm.Request{})).Err == nil {
		t.Fatal("unregistered route")
	}
	r.Fallback = &agent.Runner{Client: constClient{content: "fallback"}}
	if out := agent.CollectOutcome(r.Run(t.Context(), llm.Request{})); !out.IsDone() || out.Response.Content != "fallback" {
		t.Fatal(out)
	}
	r.Route = func(context.Context, llm.Request) (string, error) { return "", context.Canceled }
	if out := agent.CollectOutcome(r.Run(t.Context(), llm.Request{})); !errors.Is(out.Err, context.Canceled) {
		t.Fatal(out)
	}
}

func TestVoteSelector(t *testing.T) {
	cands := []*llm.Response{{Content: "a"}, {Content: "B"}, {Content: "b"}}
	key := func(r *llm.Response) string { return strings.ToLower(r.Content) }
	if i, err := agent.VoteSelector(0, key)(t.Context(), llm.Request{}, cands); err != nil || i != 1 {
		t.Fatal(i, err)
	}
	for _, sel := range []agent.Selector{agent.VoteSelector(1, nil), agent.VoteSelector(3, key)} {
		if _, err := sel(t.Context(), llm.Request{}, cands); !errors.Is(err, agent.ErrNoConsensus) {
			t.Fatal(err)
		}
	}
	client := &taskClient{}
	best := &agent.BestOfN{Agent: &agent.Runner{Client: client}, N: 3, Select: agent.VoteSelector(0, nil)}
	out := agent.CollectOutcome(best.Run(t.Context(), llm.Request{Messages: []llm.Message{{Role: llm.User, Content: "yes"}}}))
	if !out.IsDone() || out.Usage.InputTokens != 15 {
		t.Fatal(out)
	}
}

func TestRouterStopStream(t *testing.T) {
	r := &agent.Router{
		Route:  func(context.Context, llm.Request) (string, error) { return "ok", nil },
		Routes: map[string]agent.Agent{"ok": agenttest.NewRunner(agenttest.NewResponseBuilder().AddText("token").Build())},
	}
	for ev := range r.Run(t.Context(), llm.Request{}) {
		if ev.Type != agent.EventToken {
			t.Fatal(ev)
		}
		break
	}
}

func TestStopBeforeTool(t *testing.T) {
	for _, approval := range []agent.Permission{agent.PermitAllow, agent.PermitAsk} {
		called := false
		tool := agent.MustTypedFunc("save", "", func(context.Context, struct{}) (string, error) { called = true; return "ok", nil }, agent.WithToolPermission(approval))
		r := agenttest.NewRunner(agenttest.NewResponseBuilder().AddToolCall("id", "save", "{}").Build(), tool)
		seq := r.Run(t.Context(), llm.Request{})
		if approval == agent.PermitAsk {
			paused := agent.CollectOutcome(seq)
			if !paused.IsPaused() {
				t.Fatal(paused)
			}
			seq = r.Continue(t.Context(), paused.RunID, []agent.Resolution{{ID: "id", Approved: true}})
		}
		stopped := false
		for ev := range seq {
			if ev.Type == agent.EventToolStart {
				stopped = true
				break
			}
		}
		if !stopped || called {
			t.Fatalf("approval=%v stopped=%v called=%v", approval, stopped, called)
		}
	}
}
