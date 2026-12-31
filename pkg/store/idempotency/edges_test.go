package idempotency_test

import (
	"errors"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/rushteam/beauty/pkg/store/idempotency"
	"github.com/rushteam/beauty/pkg/store/kvstore"
)

func TestWaitersNeverSeeFalseSuccess(t *testing.T) {
	for _, abort := range []string{"panic", "release"} {
		t.Run(abort, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := idempotency.New[int]()
				defer s.Stop()
				unblock := make(chan struct{})
				if abort == "panic" {
					go func() {
						defer func() {
							if recover() != "failure" {
								t.Error("panic not propagated")
							}
						}()
						_, _, _ = s.Do("k", func() (int, error) { <-unblock; panic("failure") })
					}()
					synctest.Wait()
				} else if _, err := s.Acquire("k"); err != nil {
					t.Fatal(err)
				}
				waited := make(chan error, 1)
				go func() {
					_, err, _ := s.Do("k", func() (int, error) { t.Error("duplicate execution"); return 42, nil })
					waited <- err
				}()
				synctest.Wait()
				if abort == "panic" {
					close(unblock)
				} else {
					s.Release("k")
				}
				if err := <-waited; !errors.Is(err, idempotency.ErrAborted) {
					t.Error("waiter received false success")
				}
				if v, err := s.Acquire("k"); v != nil || err != nil {
					t.Fatal(v, err)
				}
				s.Release("k")
			})
		})
	}
}

func TestGuardFinalizedOnce(t *testing.T) {
	s := idempotency.New[int]()
	defer s.Stop()
	if _, err := s.Acquire("k"); err != nil {
		t.Fatal(err)
	}
	s.Commit("k", 42)
	cached, err := s.Acquire("k")
	if err != nil || cached == nil {
		t.Fatal(cached, err)
	}
	*cached = 5
	if v, _ := s.Get("k"); v != 42 {
		t.Error("cached result was mutated", v)
	}
	func() {
		defer func() {
			if recover() != nil {
				t.Error("duplicate commit panicked")
			}
		}()
		s.Commit("k", 99)
	}()
	s.Release("k")
	if v, ok := s.Get("k"); !ok || v != 42 {
		t.Error("finalized result lost", v, ok)
	}
}

func TestGuardReplaysCachedFailure(t *testing.T) {
	s := idempotency.New[int](idempotency.WithCacheErrors(true))
	defer s.Stop()
	want := errors.New("failed")
	s.Do("k", func() (int, error) { return 0, want })
	if cached, err := s.Acquire("k"); cached != nil || !errors.Is(err, want) {
		t.Error(cached, err)
	}
}

func TestSharedDoRespectsGuard(t *testing.T) {
	backend := kvstore.NewMemory()
	defer backend.Stop()
	owner := idempotency.New[int](idempotency.WithStore(backend))
	defer owner.Stop()
	other := idempotency.New[int](idempotency.WithStore(backend))
	defer other.Stop()
	if _, err := owner.Acquire("k"); err != nil {
		t.Fatal(err)
	}
	_, err, _ := other.Do("k", func() (int, error) { t.Error("ran despite active guard"); return 0, nil })
	if !errors.Is(err, idempotency.ErrConflict) {
		t.Fatal(err)
	}
}

func TestConcurrentGuardFinalization(t *testing.T) {
	s := idempotency.New[int]()
	defer s.Stop()
	if _, err := s.Acquire("k"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() { s.Commit("k", i) })
	}
	wg.Wait()
	v, ok := s.Get("k")
	if !ok || v < 0 || v >= 32 {
		t.Fatal(v, ok)
	}
	s.Release("k")
	if next, ok := s.Get("k"); !ok || next != v {
		t.Fatal(next, ok)
	}
}
