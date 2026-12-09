package workflow_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent/workflow"
)

func TestCheckpointStoreTimeTravel(t *testing.T) {
	var calls []string
	wf := chain(t, "v1", &calls)
	store := workflow.NewMemoryCheckpointStore()
	eng := workflow.NewEngine(wf, workflow.WithCheckpointStore(store))
	ctx := context.Background()

	if _, err := eng.Run(ctx, llm.Request{}, workflow.WithRunID("order-1")); err != nil {
		t.Fatal(err)
	}
	history, err := store.ListCheckpoints(ctx, "order-1")
	if err != nil {
		t.Fatal(err)
	}
	var nodes []workflow.NodeID
	for _, cp := range history {
		nodes = append(nodes, cp.CurrentNode)
		if cp.RunID != "order-1" {
			t.Fatalf("checkpoint run id = %q", cp.RunID)
		}
	}
	if !slices.Equal(nodes, []workflow.NodeID{"a", "b", "c"}) {
		t.Fatalf("history = %v", nodes)
	}

	// 回到 a 之后重跑:b、c 再执行一次,新检查点追加在后面。
	calls = nil
	if _, err := eng.Resume(ctx, history[0]); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(calls, []string{"b", "c"}) {
		t.Fatalf("calls = %v", calls)
	}
	if again, _ := store.ListCheckpoints(ctx, "order-1"); len(again) != 5 {
		t.Fatalf("回退重跑后应追加检查点, got %d", len(again))
	}
}

func TestResumeRunAfterGate(t *testing.T) {
	var calls []string
	wf := approvalFlow(t, &calls)
	store := workflow.NewMemoryCheckpointStore(workflow.WithMaxCheckpoints(2))
	ctx := context.Background()

	_, err := workflow.NewEngine(wf, workflow.WithCheckpointStore(store)).Run(ctx, llm.Request{}, workflow.WithRunID("r1"))
	if _, ok := errors.AsType[*workflow.InterruptError](err); !ok {
		t.Fatalf("应停在关口: %v", err)
	}

	// 模拟另一个进程:新引擎只凭 runID 恢复。
	out, err := workflow.NewEngine(wf, workflow.WithCheckpointStore(store)).
		ResumeRun(ctx, "r1", workflow.WithAnswer(workflow.Answer{Approved: true}))
	if err != nil {
		t.Fatal(err)
	}
	if out.Content != "v1" {
		t.Fatalf("out = %q", out.Content)
	}
	if list, _ := store.ListCheckpoints(ctx, "r1"); len(list) != 2 {
		t.Fatalf("应只保留最近 2 个检查点, got %d", len(list))
	}

	if _, err := workflow.NewEngine(wf, workflow.WithCheckpointStore(store)).ResumeRun(ctx, "missing"); !errors.Is(err, workflow.ErrNoCheckpoint) {
		t.Fatalf("err = %v", err)
	}
}

func TestEventsCarryRunID(t *testing.T) {
	var calls []string
	for ev, err := range workflow.NewEngine(chain(t, "v1", &calls)).RunIter(context.Background(), llm.Request{}, workflow.WithRunID("x")) {
		if err != nil {
			t.Fatal(err)
		}
		if ev.RunID != "x" {
			t.Fatalf("event %s run id = %q", ev.Type, ev.RunID)
		}
	}
}

func TestAutoDeleteCheckpoints(t *testing.T) {
	var calls []string
	store := workflow.NewMemoryCheckpointStore()
	ctx := context.Background()
	eng := workflow.NewEngine(chain(t, "v1", &calls),
		workflow.WithCheckpointStore(store),
		workflow.WithAutoDeleteCheckpoints())
	if _, err := eng.Run(ctx, llm.Request{}, workflow.WithRunID("ok")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LatestCheckpoint(ctx, "ok"); !errors.Is(err, workflow.ErrNoCheckpoint) {
		t.Fatalf("成功后应清理: %v", err)
	}

	var hit []string
	_, err := workflow.NewEngine(approvalFlow(t, &hit),
		workflow.WithCheckpointStore(store),
		workflow.WithAutoDeleteCheckpoints()).Run(ctx, llm.Request{}, workflow.WithRunID("paused"))
	pausedAt(t, err, "review")
	if _, err := store.LatestCheckpoint(ctx, "paused"); err != nil {
		t.Fatalf("暂停时不应清理: %v", err)
	}
}
