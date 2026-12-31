package circuitbreaker

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var errTest = errors.New("test error")

// waitTransitions 轮询直到回调投递到 n 条。回调异步执行,不能用固定 sleep 等待。
func waitTransitions(t *testing.T, mu *sync.Mutex, got *[]string, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		l := len(*got)
		mu.Unlock()
		if l >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("callbacks = %d, want %d", l, n)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestBreaker_ClosedToOpen(t *testing.T) {
	var mu sync.Mutex
	var transitions []string
	b := New(
		WithThreshold(0.5),
		WithWindow(10*time.Second),
		WithMinRequests(4),
		WithOnStateChange(func(from, to State) {
			mu.Lock()
			transitions = append(transitions, from.String()+"->"+to.String())
			mu.Unlock()
		}),
	)

	if b.State() != StateClosed {
		t.Fatalf("initial state = %v, want closed", b.State())
	}

	// 4 requests: 2 ok, 2 fail => 50% error rate => triggers open
	b.Do(func() error { return nil })
	b.Do(func() error { return nil })
	b.Do(func() error { return errTest })
	b.Do(func() error { return errTest })

	if b.State() != StateOpen {
		t.Fatalf("state = %v, want open", b.State())
	}
	waitTransitions(t, &mu, &transitions, 1)
	mu.Lock()
	defer mu.Unlock()
	if len(transitions) != 1 || transitions[0] != "closed->open" {
		t.Fatalf("transitions = %v", transitions)
	}
}

func TestBreaker_OpenRejectsRequests(t *testing.T) {
	b := New(WithThreshold(0.1), WithMinRequests(1), WithCooldown(time.Hour))
	b.Do(func() error { return errTest })

	err := b.Do(func() error { return nil })
	if !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("want ErrCircuitOpen, got %v", err)
	}
}

func TestBreaker_HalfOpenToClosedOnSuccess(t *testing.T) {
	var mu sync.Mutex
	var transitions []string
	b := New(
		WithThreshold(0.5),
		WithMinRequests(2),
		WithCooldown(10*time.Millisecond),
		WithHalfOpenMax(2),
		WithOnStateChange(func(from, to State) {
			mu.Lock()
			transitions = append(transitions, from.String()+"->"+to.String())
			mu.Unlock()
		}),
	)

	// Trip the breaker
	b.Do(func() error { return errTest })
	b.Do(func() error { return errTest })

	if b.State() != StateOpen {
		t.Fatalf("state = %v, want open", b.State())
	}

	// Wait for cooldown
	time.Sleep(20 * time.Millisecond)

	if b.State() != StateHalfOpen {
		t.Fatalf("state = %v, want half-open", b.State())
	}

	// Successful probes
	b.Do(func() error { return nil })
	b.Do(func() error { return nil })

	if b.State() != StateClosed {
		t.Fatalf("state = %v, want closed", b.State())
	}

	expected := []string{"closed->open", "open->half-open", "half-open->closed"}
	waitTransitions(t, &mu, &transitions, len(expected))
	mu.Lock()
	defer mu.Unlock()
	if len(transitions) != len(expected) {
		t.Fatalf("transitions = %v, want %v", transitions, expected)
	}
	for i, e := range expected {
		if transitions[i] != e {
			t.Fatalf("transitions[%d] = %v, want %v", i, transitions[i], e)
		}
	}
}

func TestBreaker_HalfOpenToOpenOnFailure(t *testing.T) {
	b := New(
		WithThreshold(0.5),
		WithMinRequests(2),
		WithCooldown(10*time.Millisecond),
		WithHalfOpenMax(3),
	)

	b.Do(func() error { return errTest })
	b.Do(func() error { return errTest })

	time.Sleep(20 * time.Millisecond)
	if b.State() != StateHalfOpen {
		t.Fatalf("state = %v, want half-open", b.State())
	}

	// One failure in half-open goes back to open
	b.Do(func() error { return errTest })

	if b.State() != StateOpen {
		t.Fatalf("state = %v, want open", b.State())
	}
}

func TestBreaker_WindowReset(t *testing.T) {
	b := New(
		WithThreshold(0.5),
		WithMinRequests(10),
		WithWindow(20*time.Millisecond),
	)

	// Record some failures (not enough to trip)
	for i := 0; i < 5; i++ {
		b.Do(func() error { return errTest })
	}

	// Wait for window to expire
	time.Sleep(30 * time.Millisecond)

	// Now do a request — should be in a fresh window
	b.Do(func() error { return nil })

	if b.State() != StateClosed {
		t.Fatalf("state = %v after window reset, want closed", b.State())
	}
}

func TestBreaker_BelowMinRequests(t *testing.T) {
	b := New(WithThreshold(0.1), WithMinRequests(10))

	// All fail but below minRequests → stays closed
	for i := 0; i < 9; i++ {
		b.Do(func() error { return errTest })
	}

	if b.State() != StateClosed {
		t.Fatalf("state = %v, want closed (below minRequests)", b.State())
	}
}

func TestBreaker_Concurrent(t *testing.T) {
	b := New(
		WithThreshold(0.6),
		WithMinRequests(20),
		WithWindow(5*time.Second),
		WithCooldown(10*time.Millisecond),
		WithHalfOpenMax(5),
	)

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			b.Do(func() error {
				if n%3 == 0 {
					return errTest
				}
				return nil
			})
		}(i)
	}
	wg.Wait()

	// Just verify no panics and state is valid
	s := b.State()
	if s != StateClosed && s != StateOpen && s != StateHalfOpen {
		t.Fatalf("invalid state %v", s)
	}
}

func TestBreaker_HalfOpenMaxEnforced(t *testing.T) {
	b := New(
		WithThreshold(0.5),
		WithMinRequests(2),
		WithCooldown(10*time.Millisecond),
		WithHalfOpenMax(1),
	)

	b.Do(func() error { return errTest })
	b.Do(func() error { return errTest })
	time.Sleep(20 * time.Millisecond)

	if b.State() != StateHalfOpen {
		t.Fatalf("state = %v, want half-open", b.State())
	}

	// Launch many concurrent Do calls; only 1 should actually execute fn
	var executed atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b.Do(func() error {
				executed.Add(1)
				time.Sleep(10 * time.Millisecond)
				return nil
			})
		}()
	}
	wg.Wait()

	if n := executed.Load(); n > 1 {
		t.Fatalf("executed = %d, want <= 1 (halfOpenMax enforcement)", n)
	}
}

func TestBreaker_StaleClosedResultDiscarded(t *testing.T) {
	b := New(
		WithThreshold(0.5),
		WithMinRequests(2),
		WithCooldown(10*time.Millisecond),
		WithHalfOpenMax(2),
	)

	b.Do(func() error { return errTest })
	b.Do(func() error { return errTest })
	time.Sleep(20 * time.Millisecond)

	// Now half-open; successful probes close it
	b.Do(func() error { return nil })
	b.Do(func() error { return nil })

	if b.State() != StateClosed {
		t.Fatalf("state = %v, want closed", b.State())
	}

	// Verify counters are clean (fresh window after recovery)
	if f := b.Failures(); f != 0 {
		t.Fatalf("failures = %d after recovery, want 0", f)
	}
}

func TestBreaker_SuccessesAndFailures(t *testing.T) {
	b := New(WithMinRequests(100))

	b.Do(func() error { return nil })
	b.Do(func() error { return nil })
	b.Do(func() error { return errTest })

	if s := b.Successes(); s != 2 {
		t.Fatalf("successes = %d, want 2", s)
	}
	if f := b.Failures(); f != 1 {
		t.Fatalf("failures = %d, want 1", f)
	}
}

func TestBreaker_OnChangeCallbackPanicRecovered(t *testing.T) {
	b := New(
		WithThreshold(0.5),
		WithMinRequests(2),
		WithOnStateChange(func(from, to State) {
			panic("callback panic")
		}),
	)

	b.Do(func() error { return errTest })
	b.Do(func() error { return errTest })

	// Should not panic; state should still transition
	time.Sleep(5 * time.Millisecond)
	if b.State() != StateOpen {
		t.Fatalf("state = %v, want open", b.State())
	}
}

func TestStaleHalfOpenResultDoesNotFreeSlot(t *testing.T) {
	b := New(WithHalfOpenMax(1))
	b.state = StateHalfOpen
	b.epoch = 2
	b.halfInflight = 1
	b.recordHalfOpen(nil, 1)
	if err := b.Do(func() error { return nil }); err != ErrCircuitOpen {
		t.Errorf("unexpected probe: %v", err)
	}
}

func TestPanicDoesNotLeakProbe(t *testing.T) {
	b := New(WithHalfOpenMax(1))
	b.state = StateHalfOpen
	func() {
		defer func() {
			if recover() != "probe" {
				t.Error("panic not propagated")
			}
		}()
		_ = b.Do(func() error { panic("probe") })
	}()
	if b.State() != StateOpen || b.halfInflight != 0 {
		t.Fatalf("state=%v inflight=%d", b.State(), b.halfInflight)
	}
}
