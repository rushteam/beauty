package session_test

import (
	"context"
	"errors"
	"testing"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/llm/agent/session"
)

func TestForkAtCompletedTurn(t *testing.T) {
	ctx := context.Background()
	store, err := session.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr := &session.Manager{Store: store}
	toolTurn := &pauseContinueAgent{}
	out := mgr.Run(ctx, "source", toolTurn, user("first question"))
	if !out.IsPaused() {
		t.Fatalf("expected pause, got %+v", out)
	}
	if _, err := mgr.ForkAtTurn(ctx, "source", "branch", out.RunID); !errors.Is(err, session.ErrForkTurnIncomplete) {
		t.Fatalf("fork paused turn: %v", err)
	}
	out = mgr.Continue(ctx, "source", toolTurn, nil)
	if _, err := out.Final(); err != nil {
		t.Fatal(err)
	}
	cut := out.RunID

	c := &replyClient{reply: "later answer"}
	r := &agent.Runner{Client: c}
	if _, err := mgr.Run(ctx, "source", r, user("later question")).Final(); err != nil {
		t.Fatal(err)
	}
	source, err := store.Load(ctx, "source")
	if err != nil {
		t.Fatal(err)
	}
	if err := source.SetMeta("approval_rules", []string{"shell"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(ctx, source); err != nil {
		t.Fatal(err)
	}

	branch, err := mgr.ForkAtTurn(ctx, "source", "branch", cut)
	if err != nil {
		t.Fatal(err)
	}
	if branch.PendingRunID != "" || len(branch.Metadata) != 0 || len(branch.Runs) != 1 || branch.Runs[0].ID != cut {
		t.Fatalf("unexpected branch state: %+v", branch)
	}
	msgs := branch.Messages
	if len(msgs) != 4 || msgs[0].Content != "first question" || len(msgs[1].ToolCalls) != 1 ||
		msgs[2].Role != llm.Tool || msgs[2].ToolCallID != msgs[1].ToolCalls[0].ID || msgs[2].Content != "echoed" || msgs[3].Content != "done" {
		t.Fatalf("unexpected branch history: %+v", msgs)
	}
	events, err := store.LoadEvents(ctx, "branch")
	if err != nil || len(events) != 6 || events[4].Kind != session.EventTurnCompleted || events[5].ForkFrom != "source" {
		t.Fatalf("unexpected branch events: %+v, %v", events, err)
	}
	if _, err := mgr.Run(ctx, branch.ID, r, user("alternative")).Final(); err != nil {
		t.Fatal(err)
	}
	if got := c.last.Messages; len(got) != 5 || got[4].Content != "alternative" {
		t.Fatalf("new run received the wrong history: %+v", got)
	}
	if _, err := mgr.ForkAtTurn(ctx, "source", "branch", cut); !errors.Is(err, session.ErrForkTargetExists) {
		t.Fatalf("fork over existing branch: %v", err)
	}
	if _, err := mgr.ForkAtTurn(ctx, "branch", "nested", cut); err != nil {
		t.Fatalf("fork inherited turn: %v", err)
	}
}

type failForkSave struct {
	*session.MemoryStore
	fail bool
}

func (s *failForkSave) Save(ctx context.Context, state *session.Session) error {
	if s.fail && state.ID == "target" {
		return errors.New("temporary save error")
	}
	return s.MemoryStore.Save(ctx, state)
}

func TestForkLegacyTurnAndRetry(t *testing.T) {
	ctx := context.Background()
	store := &failForkSave{MemoryStore: session.NewMemoryStore(), fail: true}
	mgr := &session.Manager{Store: store}
	const runID = "legacy"
	if err := store.Save(ctx, &session.Session{ID: "source", Runs: []session.Run{{ID: runID, Status: agent.StatusDone}}}); err != nil {
		t.Fatal(err)
	}
	if err := session.RecordMessages(ctx, store, "source", 0, runID, []llm.Message{
		{Role: llm.User, Content: "question"},
		{Role: llm.Assistant, ToolCalls: []llm.ToolCall{{ID: "tool-1", Name: "search"}}},
		{Role: llm.Tool, ToolCallID: "tool-1", Content: "result"},
		{Role: llm.Assistant, Content: "answer"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.ForkAtTurn(ctx, "source", "target", runID); err == nil {
		t.Fatal("expected the first save to fail")
	}
	store.fail = false
	branch, err := mgr.ForkAtTurn(ctx, "source", "target", runID)
	if err != nil || len(branch.Messages) != 4 {
		t.Fatalf("retry: %+v, %v", branch, err)
	}
	events, err := store.LoadEvents(ctx, "target")
	if err != nil || len(events) != 5 {
		t.Fatalf("retry duplicated events: %d, %v", len(events), err)
	}
}

func TestForkTurnWithEmptyFinalResponse(t *testing.T) {
	ctx := context.Background()
	mgr := &session.Manager{Store: session.NewMemoryStore()}
	out := mgr.Run(ctx, "source", &agent.Runner{Client: &replyClient{}}, user("question"))
	if _, err := out.Final(); err != nil {
		t.Fatal(err)
	}
	branch, err := mgr.ForkAtTurn(ctx, "source", "branch", out.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if len(branch.Messages) != 2 || branch.Messages[1].Role != llm.Assistant {
		t.Fatalf("missing empty final response: %+v", branch.Messages)
	}
}
