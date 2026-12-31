package kvstore

import (
	"bytes"
	"context"
	"strconv"
	"time"
)

// ConditionalStore 是支持按值原子更新的可选扩展。键不存在、过期或值不符
// 均返回 false, nil。成功替换时重设 TTL，ttl <= 0 表示永久保存。
type ConditionalStore interface {
	Store
	CompareAndSwap(ctx context.Context, key string, old, value []byte, ttl time.Duration) (bool, error)
	CompareAndDelete(ctx context.Context, key string, old []byte) (bool, error)
}

var _ ConditionalStore = (*Memory)(nil)

func (m *Memory) CompareAndSwap(ctx context.Context, key string, old, value []byte, ttl time.Duration) (bool, error) {
	return m.compare(ctx, key, old, value, ttl, false)
}
func (m *Memory) CompareAndDelete(ctx context.Context, key string, old []byte) (bool, error) {
	return m.compare(ctx, key, old, nil, 0, true)
}
func (m *Memory) compare(ctx context.Context, key string, old, value []byte, ttl time.Duration, remove bool) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	now := time.Now()
	e := m.items[key]
	if e == nil || !m.alive(e, now.UnixNano()) {
		return false, nil
	}
	cur := e.val
	if e.isNum {
		cur = strconv.AppendInt(nil, e.num, 10)
	}
	if !bytes.Equal(old, cur) {
		return false, nil
	}
	if remove {
		delete(m.items, key)
	} else {
		next := &entry{val: bytes.Clone(value)}
		if ttl > 0 {
			next.expiry = now.Add(ttl).UnixNano()
		}
		m.items[key] = next
	}
	return true, nil
}
