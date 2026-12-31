//go:build integration

package redis_test

import (
	"testing"
	"time"

	beautyredis "github.com/rushteam/beauty/pkg/infra/redis"
	"github.com/rushteam/beauty/pkg/store/idempotency"
)

func TestIntegration_GuardOwnership(t *testing.T) {
	ctx := t.Context()
	raw := newRawClient(t)
	prefix := "beauty-test:guard:" + time.Now().Format("150405.000000000") + ":"
	backend := beautyredis.NewStore(raw, beautyredis.WithStoreKeyPrefix(prefix))
	a := idempotency.New[int](idempotency.WithStore(backend), idempotency.WithTTL(time.Minute))
	defer a.Stop()
	b := idempotency.New[int](idempotency.WithStore(backend), idempotency.WithTTL(time.Minute))
	defer b.Stop()
	defer backend.Delete(ctx, "idem:k")
	old, _, err := a.AcquireGuard(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.PExpire(ctx, prefix+"idem:k", time.Millisecond).Err(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		_, ok, err := backend.Get(ctx, "idem:k")
		if err != nil || time.Now().After(deadline) {
			t.Fatal("expiry", err)
		}
		if !ok {
			break
		}
		time.Sleep(time.Millisecond)
	}
	current, _, err := b.AcquireGuard(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Commit(ctx, 3); err != idempotency.ErrOwnershipLost {
		t.Fatal(err)
	}
	if err := old.Release(ctx); err != idempotency.ErrOwnershipLost {
		t.Fatal(err)
	}
	if err := current.Commit(ctx, 42); err != nil {
		t.Fatal(err)
	}
	if v, ok := a.Get("k"); !ok || v != 42 {
		t.Fatal(v, ok)
	}
	if ttl, ok, err := backend.TTL(ctx, "idem:k"); err != nil || !ok || ttl <= 0 || ttl > time.Minute {
		t.Fatal(ttl, ok, err)
	}
	g, _, err := a.AcquireGuard(ctx, "release")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Release(ctx); err != nil {
		t.Fatal(err)
	}
}
