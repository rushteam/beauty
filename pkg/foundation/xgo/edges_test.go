package xgo

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCanceledGroupTasksComplete(t *testing.T) {
	p := New(WithSetCap(1))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	wg := p.NewWaitGroup()
	wg.GoWithContext(ctx, func(context.Context) { t.Error("ran canceled work") })
	eg, _ := p.NewErrorGroupWithContext(t.Context())
	want := errors.New("first error")
	eg.Go(func() error { return want })
	eg.Go(func() error { t.Error("ran after group cancellation"); return nil })
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { wg.Wait(); waited <- eg.Wait() }()
	select {
	case err := <-waited:
		if err != want {
			t.Error(err)
		}
	case <-time.After(200 * time.Millisecond):
		t.Error("Wait stuck on skipped tasks")
	}
}

func TestErrorGroupPanicReported(t *testing.T) {
	p := New(WithPanicHandler(func(string, any, []byte) {}))
	defer p.Close()
	eg := p.NewErrorGroup()
	eg.Go(func() error { panic("failure") })
	if err := eg.Wait(); err == nil {
		t.Fatal("panic reported success")
	}
}

func TestConcurrentWorkerCap(t *testing.T) {
	p := New(WithSetCap(2))
	var submits sync.WaitGroup
	var calls atomic.Int32
	ready, unblock := make(chan struct{}), make(chan struct{})
	for range 100 {
		submits.Go(func() {
			<-ready
			p.Go(func() { <-unblock; calls.Add(1) })
		})
	}
	close(ready)
	submits.Wait()
	if n := p.Workers(); n > 2 {
		t.Errorf("workers=%d", n)
	}
	close(unblock)
	if err := p.Close(); err != nil || calls.Load() != 100 || p.PendingTasks() != 0 {
		t.Fatalf("close=%v calls=%d pending=%d", err, calls.Load(), p.PendingTasks())
	}
}

func TestGoexitDoesNotStrandQueue(t *testing.T) {
	p := New(WithSetCap(1))
	gate := make(chan struct{})
	p.Go(func() { <-gate; runtime.Goexit() })
	var called atomic.Bool
	p.Go(func() { called.Store(true) })
	close(gate)
	if err := p.CloseWithTimeout(time.Second); err != nil || !called.Load() || p.PendingTasks() != 0 {
		t.Fatal(err, called.Load(), p.PendingTasks())
	}
}

func TestSubmissionRacingClose(t *testing.T) {
	p := New(WithSetCap(2))
	start := make(chan struct{})
	var senders sync.WaitGroup
	var ran atomic.Int32
	var rejected atomic.Int32
	for range 8 {
		senders.Go(func() {
			eg := p.NewErrorGroup()
			<-start
			eg.Go(func() error { ran.Add(1); return nil })
			if err := eg.Wait(); errors.Is(err, ErrPoolClosed) {
				rejected.Add(1)
			} else if err != nil {
				t.Error(err)
			}
		})
	}
	close(start)
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	senders.Wait()
	if ran.Load()+rejected.Load() != 8 || p.Workers() != 0 || p.PendingTasks() != 0 {
		t.Error(ran.Load(), rejected.Load())
	}
}
