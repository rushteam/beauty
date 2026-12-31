package consul

import (
	"context"
	"sync"
	"testing"
	"time"
)

type memEntry struct {
	val   []byte
	index uint64
}

// memKV 按 Consul CAS 的规则模拟 ModifyIndex：index 为 0 只创建，否则必须相等才覆盖。
type memKV struct {
	mu    sync.Mutex
	items map[string]memEntry
	seq   uint64
	// afterGet 在 Get 返回前、锁外调用，用于注入并发写入。
	afterGet func(key string)
}

func newMemKV() *memKV { return &memKV{items: map[string]memEntry{}} }

func (m *memKV) Get(_ context.Context, key string) ([]byte, uint64, bool, error) {
	m.mu.Lock()
	e, ok := m.items[key]
	hook := m.afterGet
	m.mu.Unlock()
	if hook != nil {
		hook(key)
	}
	if !ok {
		return nil, 0, false, nil
	}
	cp := make([]byte, len(e.val))
	copy(cp, e.val)
	return cp, e.index, true, nil
}

func (m *memKV) CAS(_ context.Context, key string, value []byte, index uint64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.items[key]
	if !ok {
		if index != 0 {
			return false, nil
		}
	} else if e.index != index {
		return false, nil
	}
	m.seq++
	cp := make([]byte, len(value))
	copy(cp, value)
	m.items[key] = memEntry{val: cp, index: m.seq}
	return true, nil
}

func (m *memKV) Put(_ context.Context, key string, value []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq++
	cp := make([]byte, len(value))
	copy(cp, value)
	m.items[key] = memEntry{val: cp, index: m.seq}
	return nil
}

func (m *memKV) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	delete(m.items, key)
	m.mu.Unlock()
	return nil
}

func (m *memKV) DeleteCAS(_ context.Context, key string, index uint64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.items[key]
	if !ok || e.index != index {
		return false, nil
	}
	delete(m.items, key)
	return true, nil
}

func TestStoreExpiredCleanupKeepsConcurrentWrite(t *testing.T) {
	kv := newMemKV()
	s := newStore(kv)
	ctx := context.Background()
	if ok, err := s.SetNX(ctx, "nonce", []byte("old"), 10*time.Millisecond); err != nil || !ok {
		t.Fatalf("setnx = %v, %v", ok, err)
	}
	time.Sleep(20 * time.Millisecond)

	// 读到过期值之后、清理之前，另一实例抢先写入新 nonce。
	var once sync.Once
	kv.afterGet = func(string) {
		once.Do(func() {
			other := newStore(kv)
			kv.afterGet = nil
			if ok, err := other.SetNX(ctx, "nonce", []byte("new"), time.Minute); err != nil || !ok {
				t.Errorf("concurrent setnx = %v, %v", ok, err)
			}
		})
	}
	if _, ok, err := s.Get(ctx, "nonce"); err != nil || ok {
		t.Fatalf("expired get ok=%v err=%v", ok, err)
	}
	if b, ok, err := s.Get(ctx, "nonce"); err != nil || !ok || string(b) != "new" {
		t.Fatalf("concurrent write lost: %q, %v, %v", b, ok, err)
	}
	if ok, err := s.SetNX(ctx, "nonce", []byte("replay"), time.Minute); err != nil || ok {
		t.Fatalf("replay setnx = %v, %v", ok, err)
	}
}

func TestStoreSetNXIncrTTL(t *testing.T) {
	s := newStore(newMemKV(), WithStoreKeyPrefix("beauty/"))
	ctx := context.Background()

	if v, err := s.Incr(ctx, "n", 3, time.Second); err != nil || v != 3 {
		t.Fatalf("incr#1 = %d, %v", v, err)
	}
	time.Sleep(30 * time.Millisecond)
	d1, ok, err := s.TTL(ctx, "n")
	if err != nil || !ok || d1 <= 0 || d1 > time.Second {
		t.Fatalf("ttl = %v, %v, %v", d1, ok, err)
	}
	if v, err := s.Incr(ctx, "n", 2, time.Second); err != nil || v != 5 {
		t.Fatalf("incr#2 = %d, %v", v, err)
	}
	d2, _, err := s.TTL(ctx, "n")
	if err != nil || d2 > d1 {
		t.Fatalf("incr refreshed ttl: before %v after %v err %v", d1, d2, err)
	}
	if got, ok, err := s.GetInt(ctx, "n"); err != nil || !ok || got != 5 {
		t.Fatalf("getint = %d, %v, %v", got, ok, err)
	}

	if ok, err := s.SetNX(ctx, "once", []byte("a"), time.Minute); err != nil || !ok {
		t.Fatalf("setnx#1 = %v, %v", ok, err)
	}
	if ok, err := s.SetNX(ctx, "once", []byte("b"), time.Minute); err != nil || ok {
		t.Fatalf("setnx#2 = %v, %v", ok, err)
	}
	if b, ok, err := s.Get(ctx, "once"); err != nil || !ok || string(b) != "a" {
		t.Fatalf("get = %q, %v, %v", b, ok, err)
	}

	if _, ok, err := s.Get(ctx, "missing"); err != nil || ok {
		t.Fatalf("missing get ok=%v err=%v", ok, err)
	}
	if err := s.Delete(ctx, "n"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.GetInt(ctx, "n"); ok {
		t.Fatal("deleted key still present")
	}

	if err := s.Set(ctx, "forever", []byte("x"), 0); err != nil {
		t.Fatal(err)
	}
	if d, ok, err := s.TTL(ctx, "forever"); err != nil || !ok || d != absentTTL {
		t.Fatalf("forever ttl = %v, %v, %v", d, ok, err)
	}
}

func TestStoreExpiryAllowsReuse(t *testing.T) {
	s := newStore(newMemKV())
	ctx := context.Background()
	if ok, err := s.SetNX(ctx, "nonce", []byte("1"), 20*time.Millisecond); err != nil || !ok {
		t.Fatalf("setnx = %v, %v", ok, err)
	}
	time.Sleep(30 * time.Millisecond)
	if _, ok, err := s.Get(ctx, "nonce"); err != nil || ok {
		t.Fatalf("expired get ok=%v err=%v", ok, err)
	}
	if ok, err := s.SetNX(ctx, "nonce", []byte("2"), time.Minute); err != nil || !ok {
		t.Fatalf("reuse setnx = %v, %v", ok, err)
	}
	if b, _, _ := s.Get(ctx, "nonce"); string(b) != "2" {
		t.Fatalf("got %q", b)
	}
}

func TestStoreConcurrentSetNXAndIncr(t *testing.T) {
	s := newStore(newMemKV())
	ctx := context.Background()
	const n = 32
	var wg sync.WaitGroup
	var wins int
	var mu sync.Mutex
	wg.Add(n * 2)
	for range n {
		go func() {
			defer wg.Done()
			ok, err := s.SetNX(ctx, "once", []byte("v"), time.Minute)
			if err != nil {
				t.Errorf("setnx: %v", err)
				return
			}
			if ok {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := s.Incr(ctx, "c", 1, time.Minute); err != nil {
				t.Errorf("incr: %v", err)
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("setnx wins = %d, want 1", wins)
	}
	if got, ok, err := s.GetInt(ctx, "c"); err != nil || !ok || got != n {
		t.Fatalf("incr total = %d, %v, %v", got, ok, err)
	}
}

func TestConditionalWriteChecksIndex(t *testing.T) {
	ctx := t.Context()
	kv := newMemKV()
	s := newStore(kv, WithStoreKeyPrefix("test/"))
	for _, remove := range []bool{false, true} {
		if err := s.Set(ctx, "k", []byte("old"), time.Minute); err != nil {
			t.Fatal(err)
		}
		kv.afterGet = func(key string) {
			kv.afterGet = nil
			if err := s.Set(ctx, "k", []byte("new"), time.Minute); err != nil {
				t.Error(err)
			}
		}
		var ok bool
		var err error
		if remove {
			ok, err = s.CompareAndDelete(ctx, "k", []byte("old"))
		} else {
			ok, err = s.CompareAndSwap(ctx, "k", []byte("old"), []byte("wrong"), 0)
		}
		if ok || err != nil {
			t.Fatal(ok, err)
		}
		if ok, err := s.CompareAndSwap(ctx, "k", []byte("new"), []byte("done"), time.Minute); !ok || err != nil {
			t.Fatal(ok, err)
		}
		if ok, err := s.CompareAndDelete(ctx, "k", []byte("done")); !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
}
