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

// blockingRunner 第一步调用会一直阻塞到 ctx 结束的工具;started 在工具开始执行时关闭。
func blockingRunner(store agent.RunStore) (*agent.Runner, <-chan struct{}) {
	started := make(chan struct{})
	block := agent.Tool{
		Def: llm.ToolDef{Name: "block"},
		Call: func(ctx context.Context, _ json.RawMessage) (string, error) {
			close(started)
			<-ctx.Done()
			return "", ctx.Err()
		},
	}
	fc := &fakeClient{steps: []*llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "block"}}},
		{Content: "never"},
	}}
	return &agent.Runner{Client: fc, Tools: []agent.Tool{block}, Store: store, RunLeaseTTL: 60 * time.Millisecond}, started
}

// runAsync 在后台执行 Run,返回从事件中拿到的 runID 与终态。
func runAsync(r *agent.Runner) (<-chan string, <-chan agent.RunOutcome) {
	ids := make(chan string, 1)
	done := make(chan agent.RunOutcome, 1)
	go func() {
		sent := false
		seq := func(yield func(agent.Event, error) bool) {
			for ev, err := range r.Run(context.Background(), llm.Request{Model: "m"}) {
				if !sent && ev.RunID != "" {
					ids <- ev.RunID
					sent = true
				}
				if !yield(ev, err) {
					return
				}
			}
		}
		done <- agent.CollectOutcome(seq)
	}()
	return ids, done
}

func TestRunner_CancelInProcess(t *testing.T) {
	for name, store := range map[string]agent.RunStore{
		"coordinator": agent.NewMemoryRunStore(),
		"plain":       plainStore{agent.NewMemoryRunStore()},
	} {
		t.Run(name, func(t *testing.T) {
			r, started := blockingRunner(store)
			ids, done := runAsync(r)
			runID := <-ids
			<-started
			if err := r.Cancel(context.Background(), runID); err != nil {
				t.Fatal(err)
			}
			out := <-done
			if _, err := out.Final(); !errors.Is(err, agent.ErrRunCancelRequested) {
				t.Fatalf("want ErrRunCancelRequested, got status=%s err=%v", out.Status, err)
			}
			if err := r.Cancel(context.Background(), runID); !errors.Is(err, agent.ErrRunNotActive) {
				t.Fatalf("结束后再取消应返回 ErrRunNotActive: %v", err)
			}
		})
	}
}

func TestRunner_FirstRunHoldsLease(t *testing.T) {
	store := agent.NewMemoryRunStore()
	r, started := blockingRunner(store)
	ids, done := runAsync(r)
	runID := <-ids
	<-started

	if _, err := store.Claim(context.Background(), runID, "other", time.Second); !errors.Is(err, agent.ErrRunClaimed) {
		t.Fatalf("首次 Run 期间应持有租约: %v", err)
	}
	// 模拟其他副本经 Store 请求取消:持有者在下次续约时停止。
	if err := store.RequestCancel(context.Background(), runID); err != nil {
		t.Fatal(err)
	}
	select {
	case out := <-done:
		if _, err := out.Final(); !errors.Is(err, agent.ErrRunCancelRequested) {
			t.Fatalf("want ErrRunCancelRequested, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("续约应带回取消指令")
	}
}

func TestRunner_ContinueInsideRunLoop(t *testing.T) {
	tool := agent.Tool{
		Def:        llm.ToolDef{Name: "ask"},
		Call:       func(context.Context, json.RawMessage) (string, error) { return "ok", nil },
		Permission: agent.PermitAsk,
	}
	fc := &fakeClient{steps: []*llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "ask"}}},
		{Content: "done"},
	}}
	r := &agent.Runner{Client: fc, Tools: []agent.Tool{tool}}
	var final string
	for ev, err := range r.Run(context.Background(), llm.Request{Model: "m"}) {
		if err != nil {
			t.Fatal(err)
		}
		if ev.Type == agent.EventPaused {
			// 终态事件产出前已释放租约,循环体内可直接恢复。
			out := agent.CollectOutcome(r.Continue(context.Background(), ev.RunID, []agent.Resolution{{ID: "c1", Approved: true}}))
			resp, err := out.Final()
			if err != nil {
				t.Fatal(err)
			}
			final = resp.Content
		}
	}
	if final != "done" {
		t.Fatalf("final = %q", final)
	}
}

func TestRunner_CancelUnknown(t *testing.T) {
	r := &agent.Runner{Client: &fakeClient{}}
	if err := r.Cancel(context.Background(), "nope"); !errors.Is(err, agent.ErrRunNotActive) {
		t.Fatalf("err = %v", err)
	}
}

// plainStore 只暴露 RunStore,不实现 RunCoordinator。
type plainStore struct{ s *agent.MemoryRunStore }

func (p plainStore) Save(ctx context.Context, id string, snap *agent.RunSnapshot) error {
	return p.s.Save(ctx, id, snap)
}
func (p plainStore) Load(ctx context.Context, id string) (*agent.RunSnapshot, error) {
	return p.s.Load(ctx, id)
}
func (p plainStore) Delete(ctx context.Context, id string) error { return p.s.Delete(ctx, id) }
