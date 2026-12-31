package idempotency_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rushteam/beauty/pkg/store/idempotency"
	"github.com/rushteam/beauty/pkg/store/kvstore"
)

func TestGuardOwnership(t *testing.T) {
	for _, mode := range []string{"local", "shared"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				opts := []idempotency.Option{idempotency.WithTTL(time.Second)}
				if mode == "shared" {
					backend := kvstore.NewMemory()
					defer backend.Stop()
					opts = append(opts, idempotency.WithStore(backend))
				}
				a := idempotency.New[int](opts...)
				defer a.Stop()
				b := a
				if mode == "shared" {
					b = idempotency.New[int](opts...)
					defer b.Stop()
				}
				old, hit, err := a.AcquireGuard(ctx, "k")
				if old == nil || hit != nil || err != nil {
					t.Fatal(old, hit, err)
				}
				if _, _, err := b.AcquireGuard(ctx, "k"); !errors.Is(err, idempotency.ErrConflict) {
					t.Fatal(err)
				}
				if _, err := b.Acquire("k"); !errors.Is(err, idempotency.ErrConflict) {
					t.Fatal(err)
				}
				if _, err, _ := b.Do("k", func() (int, error) { t.Fatal("ran despite guard"); return 0, nil }); err != idempotency.ErrConflict {
					t.Fatal(err)
				}
				time.Sleep(time.Second)
				if err := old.Commit(ctx, 11); err != idempotency.ErrOwnershipLost {
					t.Fatal(err)
				}
				next, _, err := b.AcquireGuard(ctx, "k")
				if err != nil || next == nil {
					t.Fatal(err)
				}
				a.Commit("k", 12)
				a.Release("k")
				if err := old.Release(ctx); err != idempotency.ErrOwnershipLost {
					t.Fatal(err)
				}
				if err := old.Commit(ctx, 13); err != idempotency.ErrOwnershipLost {
					t.Fatal(err)
				}
				time.Sleep(900 * time.Millisecond)
				if err := next.Commit(ctx, 42); err != nil {
					t.Fatal(err)
				}
				if err := next.Release(ctx); err != idempotency.ErrOwnershipLost {
					t.Fatal(err)
				}
				time.Sleep(200 * time.Millisecond)
				if g, v, err := a.AcquireGuard(ctx, "k"); g != nil || v == nil || *v != 42 || err != nil {
					t.Fatal(g, v, err)
				}
				time.Sleep(800 * time.Millisecond)
				last, _, err := a.AcquireGuard(ctx, "k")
				if err != nil || last == nil {
					t.Fatal(err)
				}
				if err := last.Release(ctx); err != nil {
					t.Fatal(err)
				}
				if cached, err := b.Acquire("k"); err != nil || cached != nil {
					t.Fatal(cached, err)
				}
				b.Commit("k", 88)
				if _, cached, err := a.AcquireGuard(ctx, "k"); err != nil || cached == nil || *cached != 88 {
					t.Fatal(cached, err)
				}
			})
		})
	}
}

func TestGuardSingleWinner(t *testing.T) {
	backend := kvstore.NewMemory()
	defer backend.Stop()
	s := idempotency.New[int](idempotency.WithStore(backend))
	defer s.Stop()
	guard, _, err := s.AcquireGuard(t.Context(), "k")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var winners atomic.Int64
	for i := range 32 {
		wg.Go(func() {
			copy := *guard
			err := copy.Commit(t.Context(), i)
			if err == nil {
				winners.Add(1)
			} else if err != idempotency.ErrOwnershipLost {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatal(winners.Load())
	}
}

func TestGuardFailurePaths(t *testing.T) {
	ctx := t.Context()
	backend := kvstore.NewMemory()
	defer backend.Stop()
	plain := struct{ kvstore.Store }{backend}
	unsupported := idempotency.New[int](idempotency.WithStore(plain))
	defer unsupported.Stop()
	if _, _, err := unsupported.AcquireGuard(ctx, "k"); err != idempotency.ErrConditionalStore {
		t.Fatal(err)
	}
	s := idempotency.New[any](idempotency.WithStore(backend))
	defer s.Stop()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := s.AcquireGuard(canceled, "k"); err != context.Canceled {
		t.Fatal(err)
	}
	guard, _, err := s.AcquireGuard(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	if err := guard.Commit(canceled, 7); err != context.Canceled {
		t.Fatal(err)
	}
	if err := guard.Commit(ctx, make(chan int)); err == nil {
		t.Fatal("marshal should fail")
	}
	if err := guard.Release(ctx); err != nil {
		t.Fatal(err)
	}
}
