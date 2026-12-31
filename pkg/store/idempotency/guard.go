package idempotency

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"time"

	"github.com/rushteam/beauty/pkg/store/kvstore"
)

var (
	// ErrOwnershipLost 表示占位已过期、被替换或已经结束。
	ErrOwnershipLost = errors.New("idempotency: guard no longer owns key")
	// ErrConditionalStore 表示后端无法原子比较占位，未取得执行权。
	ErrConditionalStore = errors.New("idempotency: conditional store required")
)

// Guard 只持有本次占位的权限。并发提交、释放或复制句柄时也只有一次可以成功。
// 该凭证只保护结果存储。业务写入仍应在目标系统中做唯一性检查。
type Guard[T any] struct {
	store      *Store[T]
	key, owner string
}

// AcquireGuard 返回 (句柄, 缓存, 错误)。只有句柄非 nil 且无错误时才可执行。
// 新占位使用 WithTTL 的时长，提交后从提交时刻重新计算结果 TTL。
// 共享存储必须实现 kvstore.ConditionalStore，无法安全更新时拒绝占位。
func (s *Store[T]) AcquireGuard(ctx context.Context, key string) (*Guard[T], *T, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	owner := processingPlaceholder + ":" + rand.Text()
	var cached *T
	var err error
	if s.cfg.store == nil {
		cached, err = s.acquireMemory(ctx, key, owner)
	} else {
		if _, ok := s.cfg.store.(kvstore.ConditionalStore); !ok {
			return nil, nil, ErrConditionalStore
		}
		cached, err = s.acquireStore(ctx, key, owner)
	}
	if err != nil || cached != nil {
		return nil, cached, err
	}
	return &Guard[T]{store: s, key: key, owner: owner}, nil, nil
}

// Commit 仅在当前占位仍归本次调用所有时发布结果。
func (g *Guard[T]) Commit(ctx context.Context, value T) error {
	if g == nil || g.store == nil {
		return ErrOwnershipLost
	}
	return g.store.finish(ctx, g.key, g.owner, &value)
}

// Release 仅释放当前占位。业务结果未知时不要主动释放。
func (g *Guard[T]) Release(ctx context.Context) error {
	if g == nil || g.store == nil {
		return ErrOwnershipLost
	}
	return g.store.finish(ctx, g.key, g.owner, nil)
}

// 仅访问持锁创建的占位的 expiry。Do 在锁外写入的结果须通过 done 同步。
func (s *Store[T]) expireGuardLocked(key string, now int64) bool {
	e := s.items[key]
	if e == nil || e.guard == "" || e.expiry == 0 || now < e.expiry {
		return false
	}
	delete(s.items, key)
	e.err = ErrAborted
	close(e.done)
	return true
}

func (s *Store[T]) finish(ctx context.Context, key, owner string, value *T) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.cfg.store == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		now := time.Now()
		s.expireGuardLocked(key, now.UnixNano())
		e := s.items[key]
		if e == nil || e.guard != owner {
			return ErrOwnershipLost
		}
		if value == nil {
			delete(s.items, key)
			e.err = ErrAborted
		} else {
			e.guard = ""
			e.result = *value
			e.expiry = now.Add(s.cfg.ttl).UnixNano()
		}
		close(e.done)
		return nil
	}
	sk := s.storeKey(key)
	backend, conditional := s.cfg.store.(kvstore.ConditionalStore)
	if !conditional && owner != processingPlaceholder {
		return ErrConditionalStore
	}
	var err error
	ok := true
	op := "delete"
	if value == nil {
		if conditional {
			ok, err = backend.CompareAndDelete(ctx, sk, []byte(owner))
		} else {
			err = s.cfg.store.Delete(ctx, sk)
		}
	} else {
		b, marshalErr := json.Marshal(*value)
		if marshalErr != nil {
			s.reportErr("marshal", key, marshalErr)
			return marshalErr
		}
		op = "set"
		if conditional {
			ok, err = backend.CompareAndSwap(ctx, sk, []byte(owner), b, s.cfg.ttl)
		} else {
			err = s.cfg.store.Set(ctx, sk, b, s.cfg.ttl)
		}
	}
	if err != nil {
		s.reportErr(op, key, err)
		return err
	}
	if !ok {
		return ErrOwnershipLost
	}
	return nil
}
