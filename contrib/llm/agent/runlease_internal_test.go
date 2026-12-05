package agent

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// fakeCoordinator 的 Renew 行为由 renew 注入;RunStore 方法只为满足接口。
type fakeCoordinator struct {
	renew   func(ctx context.Context, n int32) error
	renews  atomic.Int32
	release atomic.Int32
}

func (f *fakeCoordinator) Save(context.Context, string, *RunSnapshot) error   { return nil }
func (f *fakeCoordinator) Load(context.Context, string) (*RunSnapshot, error) { return nil, nil }
func (f *fakeCoordinator) Delete(context.Context, string) error               { return nil }

func (f *fakeCoordinator) Claim(_ context.Context, _, _ string, ttl time.Duration) (RunLease, error) {
	return RunLease{Token: "t", ExpiresAt: time.Now().Add(ttl)}, nil
}

func (f *fakeCoordinator) Renew(ctx context.Context, _ string, lease RunLease, ttl time.Duration) (RunLease, error) {
	n := f.renews.Add(1)
	if err := f.renew(ctx, n); err != nil {
		return RunLease{}, err
	}
	return RunLease{Token: lease.Token, ExpiresAt: time.Now().Add(ttl)}, nil
}

func (f *fakeCoordinator) Release(context.Context, string, RunLease) error {
	f.release.Add(1)
	return nil
}

func waitDone(t *testing.T, ctx context.Context, within time.Duration) {
	t.Helper()
	select {
	case <-ctx.Done():
	case <-time.After(within):
		t.Fatal("lease context not cancelled in time")
	}
}

func TestClaimRun_ToleratesTransientRenewError(t *testing.T) {
	f := &fakeCoordinator{renew: func(_ context.Context, n int32) error {
		if n == 1 {
			return errors.New("network blip")
		}
		return nil
	}}
	r := &Runner{Store: f, RunLeaseTTL: 90 * time.Millisecond}
	ctx, release, err := r.claimRun(context.Background(), "run")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if ctx.Err() != nil {
		t.Fatalf("瞬时续约失败不应取消 run: %v", context.Cause(ctx))
	}
	if f.renews.Load() < 3 {
		t.Fatalf("renews = %d", f.renews.Load())
	}
	release()
	if f.release.Load() != 1 {
		t.Fatal("release 应释放租约")
	}
}

func TestClaimRun_HangingRenewExpiresLocally(t *testing.T) {
	f := &fakeCoordinator{renew: func(ctx context.Context, _ int32) error {
		<-ctx.Done()
		return ctx.Err()
	}}
	r := &Runner{Store: f, RunLeaseTTL: 90 * time.Millisecond}
	start := time.Now()
	ctx, release, err := r.claimRun(context.Background(), "run")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	waitDone(t, ctx, time.Second)
	if !errors.Is(context.Cause(ctx), ErrLeaseLost) {
		t.Fatalf("cause = %v", context.Cause(ctx))
	}
	if d := time.Since(start); d > 300*time.Millisecond {
		t.Fatalf("应在租约到期附近自停, 实际 %s", d)
	}
}

func TestClaimRun_LeaseLostStopsImmediately(t *testing.T) {
	f := &fakeCoordinator{renew: func(context.Context, int32) error { return ErrLeaseLost }}
	r := &Runner{Store: f, RunLeaseTTL: 60 * time.Millisecond}
	ctx, release, err := r.claimRun(context.Background(), "run")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	waitDone(t, ctx, time.Second)
	if f.renews.Load() != 1 || !errors.Is(context.Cause(ctx), ErrLeaseLost) {
		t.Fatalf("renews=%d cause=%v", f.renews.Load(), context.Cause(ctx))
	}
	if leaseStopCause(context.Background(), ctx) == nil {
		t.Fatal("leaseStopCause 应返回 ErrLeaseLost")
	}
}

func TestClaimRun_CancelRequestedViaRenew(t *testing.T) {
	store := NewMemoryRunStore()
	r := &Runner{Store: store, RunLeaseTTL: 60 * time.Millisecond}
	if err := store.RequestCancel(context.Background(), "run"); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("无活跃租约时应返回 ErrLeaseLost, got %v", err)
	}
	ctx, release, err := r.claimRun(context.Background(), "run")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RequestCancel(context.Background(), "run"); err != nil {
		t.Fatal(err)
	}
	waitDone(t, ctx, time.Second)
	if !errors.Is(context.Cause(ctx), ErrRunCancelRequested) {
		t.Fatalf("cause = %v", context.Cause(ctx))
	}
	release()
	if _, err := store.Claim(context.Background(), "run", "next", time.Second); err != nil {
		t.Fatalf("release 后应可重新 claim: %v", err)
	}
}

func TestLeaseStopCause_IgnoresCallerCancel(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	leaseCtx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	cancelParent()
	if leaseStopCause(parent, leaseCtx) != nil {
		t.Fatal("调用方取消不应归因于租约")
	}
}
