package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
)

func TestMemoryRunStore_Lease(t *testing.T) {
	store := agent.NewMemoryRunStore()
	ctx := context.Background()
	lease, err := store.Claim(ctx, "r", "one", 40*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Claim(ctx, "r", "two", time.Second); !errors.Is(err, agent.ErrRunClaimed) {
		t.Fatalf("claim error = %v", err)
	}
	renewed, err := store.Renew(ctx, "r", lease, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if renewed.Token != lease.Token || !renewed.ExpiresAt.After(lease.ExpiresAt) {
		t.Fatalf("renewed = %+v, lease = %+v", renewed, lease)
	}
	if err := store.Release(ctx, "r", lease); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Claim(ctx, "r", "two", time.Second); err != nil {
		t.Fatalf("claim after release: %v", err)
	}
}

func TestContinue_CancelRequestedByAnotherReplica(t *testing.T) {
	started := make(chan struct{})
	slow := agent.Tool{
		Def: llm.ToolDef{Name: "slow"},
		Call: func(ctx context.Context, _ json.RawMessage) (string, error) {
			close(started)
			<-ctx.Done()
			return "", ctx.Err()
		},
		Permission: agent.PermitAsk,
	}
	fc := &fakeClient{steps: []*llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "slow"}}},
		{Content: "never"},
	}}
	store := agent.NewMemoryRunStore()
	r := &agent.Runner{Client: fc, Tools: []agent.Tool{slow}, Store: store, RunLeaseTTL: 60 * time.Millisecond}
	out := agent.CollectOutcome(r.Run(context.Background(), llm.Request{Model: "m"}))
	if !out.IsPaused() {
		t.Fatalf("want paused, got %s", out.Status)
	}

	go func() {
		<-started
		_ = store.RequestCancel(context.Background(), out.RunID)
	}()
	out = agent.CollectOutcome(r.Continue(context.Background(), out.RunID, []agent.Resolution{{ID: "c1", Approved: true}}))
	if _, err := out.Final(); !errors.Is(err, agent.ErrRunCancelRequested) {
		t.Fatalf("want ErrRunCancelRequested, got status=%s err=%v", out.Status, err)
	}
}

func TestMemoryRunStore_LeaseExpiryAllowsTakeover(t *testing.T) {
	store := agent.NewMemoryRunStore()
	ctx := context.Background()
	old, err := store.Claim(ctx, "r", "one", time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	next, err := store.Claim(ctx, "r", "two", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Renew(ctx, "r", old, time.Second); !errors.Is(err, agent.ErrLeaseLost) {
		t.Fatalf("old renew = %v", err)
	}
	if err := store.Release(ctx, "r", next); err != nil {
		t.Fatal(err)
	}
}
