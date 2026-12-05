package llmcheckpoint_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/llmcheckpoint"
)

type cancelStore interface {
	agent.RunCoordinator
	agent.RunCanceler
}

func testLeaseCancel(t *testing.T, store cancelStore) {
	t.Helper()
	ctx := context.Background()
	if err := store.RequestCancel(ctx, "r1"); !errors.Is(err, agent.ErrLeaseLost) {
		t.Fatalf("无活跃租约时应返回 ErrLeaseLost, got %v", err)
	}
	lease, err := store.Claim(ctx, "r1", "one", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	renewed, err := store.Renew(ctx, "r1", lease, time.Second)
	if err != nil || renewed.CancelRequested {
		t.Fatalf("未请求取消: %+v %v", renewed, err)
	}
	if err := store.RequestCancel(ctx, "r1"); err != nil {
		t.Fatal(err)
	}
	if err := store.RequestCancel(ctx, "r1"); err != nil {
		t.Fatalf("重复请求取消应幂等: %v", err)
	}
	renewed, err = store.Renew(ctx, "r1", lease, time.Second)
	if err != nil || !renewed.CancelRequested {
		t.Fatalf("应随续约收到取消: %+v %v", renewed, err)
	}
	if _, err := store.Claim(ctx, "r1", "two", time.Second); !errors.Is(err, agent.ErrRunClaimed) {
		t.Fatalf("请求取消不应释放租约: %v", err)
	}
	if err := store.Release(ctx, "r1", lease); err != nil {
		t.Fatalf("带取消标记的租约应可释放: %v", err)
	}
	next, err := store.Claim(ctx, "r1", "two", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	renewed, err = store.Renew(ctx, "r1", next, time.Second)
	if err != nil || renewed.CancelRequested {
		t.Fatalf("新租约不应继承旧的取消标记: %+v %v", renewed, err)
	}
}

func TestSQLiteLeaseCancel(t *testing.T) {
	store, err := llmcheckpoint.NewSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	testLeaseCancel(t, store)
}

func TestRedisLeaseCancel(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rdb.Close()
	store, err := llmcheckpoint.NewRedis(rdb)
	if err != nil {
		t.Fatal(err)
	}
	testLeaseCancel(t, store)
}
