package eval_test

import (
	"context"
	"errors"
	"testing"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/llm/agent/eval"
	"github.com/rushteam/beauty/contrib/llm/agent/workflow"
)

func TestGradeOutcome(t *testing.T) {
	cases := []struct {
		name string
		out  agent.RunOutcome
		want eval.Grade
		ok   bool
	}{
		{"clean", agent.RunOutcome{Status: agent.StatusDone, Messages: []llm.Message{{Role: llm.Tool, Content: "42"}}}, eval.Clean, true},
		{"tool error", agent.RunOutcome{Status: agent.StatusDone, Messages: []llm.Message{{Role: llm.Tool, Content: "error: boom"}}}, eval.Reworked, true},
		{"error", agent.RunOutcome{Status: agent.StatusError}, eval.Failed, true},
		{"cancelled", agent.RunOutcome{Status: agent.StatusCancelled}, eval.Failed, true},
		{"paused", agent.RunOutcome{Status: agent.StatusPaused}, 0, false},
	}
	for _, c := range cases {
		g, ok := eval.GradeOutcome(c.out)
		if g != c.want || ok != c.ok {
			t.Errorf("%s: got (%v,%v) want (%v,%v)", c.name, g, ok, c.want, c.ok)
		}
	}
}

func TestTrackerAcrossPause(t *testing.T) {
	var tr eval.Tracker
	tr.Observe(agent.Event{Type: agent.EventStep}, nil)
	tr.Observe(agent.Event{Type: agent.EventPaused}, nil)
	if _, ok := tr.Grade(); ok {
		t.Fatal("暂停不是终态")
	}
	// Continue 的事件流继续交给同一个 Tracker。
	tr.Observe(agent.Event{Type: agent.EventSteer, Result: "换个思路"}, nil)
	tr.Observe(agent.Event{Type: agent.EventFinal}, nil)
	if g, ok := tr.Grade(); !ok || g != eval.Reworked || tr.Reworks() != 1 {
		t.Fatalf("got %v %v reworks=%d", g, ok, tr.Reworks())
	}

	var failed eval.Tracker
	failed.Observe(agent.Event{}, errors.New("boom"))
	if g, ok := failed.Grade(); !ok || g != eval.Failed {
		t.Fatalf("got %v %v", g, ok)
	}
}

func TestTrackWorkflowRework(t *testing.T) {
	tries := 0
	wf, err := workflow.NewBuilder("w").
		AddNode("draft", func(context.Context, *workflow.State) (string, error) { tries++; return "", nil }).
		AddNode("check", func(context.Context, *workflow.State) (string, error) {
			if tries < 2 {
				return "", errors.New("不合格")
			}
			return "", nil
		}, workflow.WithReworkTo("draft")).
		SetEntryPoint("draft").AddEdge("draft", "check").SetFinishPoint("check").
		Build()
	if err != nil {
		t.Fatal(err)
	}

	var tr eval.Tracker
	for _, err := range eval.Track(workflow.NewEngine(wf).RunIter(context.Background(), llm.Request{}), &tr) {
		if err != nil {
			t.Fatal(err)
		}
	}
	if g, ok := tr.Grade(); !ok || g != eval.Reworked {
		t.Fatalf("got %v %v", g, ok)
	}

	var arm eval.Arm
	g, _ := tr.Grade()
	arm.Add(g)
	if arm.Reworked != 1 || arm.CleanRate() != 0 {
		t.Fatalf("arm = %+v", arm)
	}
}
