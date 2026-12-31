// Package consul 提供 Consul 客户端、配置中心、分布式锁，以及 kvstore.Store。
package consul

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/hashicorp/consul/api"

	"github.com/rushteam/beauty/pkg/store/kvstore"
)

// Store 用 Consul KV 实现 pkg/store/kvstore.Store。SetNX / Incr 走 KV.CAS
// （ModifyIndex），并发下只有一次写入成功。
//
// Consul KV 没有键级 TTL，也没有 INCR。过期时间编码在值里，由调用方时钟判断；
// 到期后的键在下次 Get / TTL 时删除，SetNX / Incr 用原 ModifyIndex 覆盖。
// 精度到纳秒，多实例需要时钟同步。适合 nonce、计数窗口、幂等占位。
//
// 值格式：1 字节版本 + 8 字节大端过期时间（Unix 纳秒，0 表示永不过期）+ 载荷。
// 零值不可用，用 NewStore / NewStoreFromConfig 构造。
type Store struct {
	kv     kvBackend
	prefix string
}

// StoreOption 配置 Store。
type StoreOption func(*Store)

// WithStoreKeyPrefix 设置 key 前缀（默认无前缀）。
func WithStoreKeyPrefix(prefix string) StoreOption {
	return func(s *Store) { s.prefix = prefix }
}

// NewStore 用已有 Consul 客户端创建 Store。client 由调用方管理生命周期。
func NewStore(client *api.Client, opts ...StoreOption) *Store {
	return newStore(consulKV{kv: client.KV()}, opts...)
}

// NewStoreFromConfig 复用 Config 建连接后创建 Store。
func NewStoreFromConfig(c *Config, opts ...StoreOption) (*Store, error) {
	client, err := NewClient(c)
	if err != nil {
		return nil, fmt.Errorf("consul kvstore: %w", err)
	}
	return NewStore(client, opts...), nil
}

func newStore(kv kvBackend, opts ...StoreOption) *Store {
	s := &Store{kv: kv}
	for _, o := range opts {
		o(s)
	}
	return s
}

func (s *Store) k(key string) string { return s.prefix + key }

const (
	valueVersion = 1
	maxCASTries  = 64
	absentTTL    = time.Duration(1<<62 - 1)
)

const (
	stMissing byte = iota
	stAlive
	stExpired
)

// kvBackend 是 CAS 所需的最小 KV 面。*api.KV 由 consulKV 适配。
type kvBackend interface {
	Get(ctx context.Context, key string) (value []byte, index uint64, found bool, err error)
	CAS(ctx context.Context, key string, value []byte, index uint64) (bool, error)
	Put(ctx context.Context, key string, value []byte) error
	Delete(ctx context.Context, key string) error
	// DeleteCAS 仅当 ModifyIndex 仍等于 index 时删除，避免删掉并发写入的新值。
	DeleteCAS(ctx context.Context, key string, index uint64) (bool, error)
}

type consulKV struct{ kv *api.KV }

func (c consulKV) Get(ctx context.Context, key string) ([]byte, uint64, bool, error) {
	pair, _, err := c.kv.Get(key, (&api.QueryOptions{}).WithContext(ctx))
	if err != nil {
		return nil, 0, false, err
	}
	if pair == nil {
		return nil, 0, false, nil
	}
	return pair.Value, pair.ModifyIndex, true, nil
}

func (c consulKV) CAS(ctx context.Context, key string, value []byte, index uint64) (bool, error) {
	ok, _, err := c.kv.CAS(&api.KVPair{Key: key, Value: value, ModifyIndex: index}, (&api.WriteOptions{}).WithContext(ctx))
	return ok, err
}

func (c consulKV) Put(ctx context.Context, key string, value []byte) error {
	_, err := c.kv.Put(&api.KVPair{Key: key, Value: value}, (&api.WriteOptions{}).WithContext(ctx))
	return err
}

func (c consulKV) Delete(ctx context.Context, key string) error {
	_, err := c.kv.Delete(key, (&api.WriteOptions{}).WithContext(ctx))
	return err
}

func (c consulKV) DeleteCAS(ctx context.Context, key string, index uint64) (bool, error) {
	ok, _, err := c.kv.DeleteCAS(&api.KVPair{Key: key, ModifyIndex: index}, (&api.WriteOptions{}).WithContext(ctx))
	return ok, err
}

func encode(payload []byte, expiry int64) []byte {
	out := make([]byte, 9+len(payload))
	out[0] = valueVersion
	binary.BigEndian.PutUint64(out[1:9], uint64(expiry))
	copy(out[9:], payload)
	return out
}

func decode(raw []byte) (payload []byte, expiry int64, err error) {
	if len(raw) < 9 || raw[0] != valueVersion {
		return nil, 0, errors.New("consul kvstore: bad value")
	}
	return raw[9:], int64(binary.BigEndian.Uint64(raw[1:9])), nil
}

func expiryAt(ttl time.Duration) int64 {
	if ttl <= 0 {
		return 0
	}
	return time.Now().Add(ttl).UnixNano()
}

// read 读取并解码。dropExpired 为 true 时用 DeleteCAS 清理过期键并按不存在返回；
// 清理失败（期间已被改写）不影响结果，新值留给下次读取。
// SetNX / Incr 需要保留 ModifyIndex 做 CAS，因此不删。
func (s *Store) read(ctx context.Context, key string, dropExpired bool) (payload []byte, expiry int64, index uint64, state byte, err error) {
	full := s.k(key)
	raw, index, found, err := s.kv.Get(ctx, full)
	if err != nil {
		return nil, 0, 0, stMissing, fmt.Errorf("consul kvstore: get %s: %w", key, err)
	}
	if !found {
		return nil, 0, 0, stMissing, nil
	}
	payload, expiry, err = decode(raw)
	if err != nil {
		return nil, 0, 0, stMissing, fmt.Errorf("%w: %s", err, key)
	}
	if expiry != 0 && time.Now().UnixNano() >= expiry {
		if dropExpired {
			_, _ = s.kv.DeleteCAS(ctx, full, index)
			return nil, 0, 0, stMissing, nil
		}
		return nil, 0, index, stExpired, nil
	}
	return payload, expiry, index, stAlive, nil
}

func (s *Store) cas(ctx context.Context, key string, payload []byte, expiry int64, index uint64) (bool, error) {
	ok, err := s.kv.CAS(ctx, s.k(key), encode(payload, expiry), index)
	if err != nil {
		return false, fmt.Errorf("consul kvstore: cas %s: %w", key, err)
	}
	return ok, nil
}

// Incr 实现 kvstore.Store。已存在的键保留原来的过期时间。
func (s *Store) Incr(ctx context.Context, key string, delta int64, ttl time.Duration) (int64, error) {
	for range maxCASTries {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		payload, expiry, index, state, err := s.read(ctx, key, false)
		if err != nil {
			return 0, err
		}
		var next int64
		switch state {
		case stMissing:
			next = delta
			expiry = expiryAt(ttl)
			index = 0
		case stExpired:
			next = delta
			expiry = expiryAt(ttl)
		default:
			cur, err := strconv.ParseInt(string(payload), 10, 64)
			if err != nil {
				return 0, fmt.Errorf("consul kvstore: incr parse %s: %w", key, err)
			}
			next = cur + delta
		}
		ok, err := s.cas(ctx, key, []byte(strconv.FormatInt(next, 10)), expiry, index)
		if err != nil {
			return 0, err
		}
		if ok {
			return next, nil
		}
	}
	return 0, fmt.Errorf("consul kvstore: incr %s: too many conflicts", key)
}

// GetInt 实现 kvstore.Store。不存在或已过期返回 (0, false, nil)。
func (s *Store) GetInt(ctx context.Context, key string) (int64, bool, error) {
	b, ok, err := s.Get(ctx, key)
	if err != nil || !ok {
		return 0, ok, err
	}
	v, err := strconv.ParseInt(string(b), 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("consul kvstore: getint parse %s: %w", key, err)
	}
	return v, true, nil
}

// Get 实现 kvstore.Store。不存在或已过期返回 (nil, false, nil)。
func (s *Store) Get(ctx context.Context, key string) ([]byte, bool, error) {
	payload, _, _, state, err := s.read(ctx, key, true)
	if err != nil || state != stAlive {
		return nil, false, err
	}
	return payload, true, nil
}

// Set 实现 kvstore.Store。ttl<=0 表示不过期。
func (s *Store) Set(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	if err := s.kv.Put(ctx, s.k(key), encode(val, expiryAt(ttl))); err != nil {
		return fmt.Errorf("consul kvstore: set %s: %w", key, err)
	}
	return nil
}

// SetNX 实现 kvstore.Store。过期键可以再次占位。
func (s *Store) SetNX(ctx context.Context, key string, val []byte, ttl time.Duration) (bool, error) {
	for range maxCASTries {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		_, _, index, state, err := s.read(ctx, key, false)
		if err != nil {
			return false, err
		}
		if state == stAlive {
			return false, nil
		}
		if state == stMissing {
			index = 0
		}
		ok, err := s.cas(ctx, key, val, expiryAt(ttl), index)
		if err != nil {
			return false, err
		}
		if ok {
			return true, nil
		}
	}
	return false, fmt.Errorf("consul kvstore: setnx %s: too many conflicts", key)
}

// TTL 实现 kvstore.Store。不存在或已过期返回 (0, false, nil)；永不过期返回一个很大的值。
func (s *Store) TTL(ctx context.Context, key string) (time.Duration, bool, error) {
	_, expiry, _, state, err := s.read(ctx, key, true)
	if err != nil || state != stAlive {
		return 0, false, err
	}
	if expiry == 0 {
		return absentTTL, true, nil
	}
	return time.Duration(expiry - time.Now().UnixNano()), true, nil
}

// Delete 实现 kvstore.Store。不存在也不报错。
func (s *Store) Delete(ctx context.Context, key string) error {
	if err := s.kv.Delete(ctx, s.k(key)); err != nil {
		return fmt.Errorf("consul kvstore: delete %s: %w", key, err)
	}
	return nil
}

var _ kvstore.Store = (*Store)(nil)

var _ kvstore.ConditionalStore = (*Store)(nil)

// 比较载荷后携带 ModifyIndex 更新，读写之间出现替换或重建时 CAS 失败。
func (s *Store) CompareAndSwap(ctx context.Context, key string, old, value []byte, ttl time.Duration) (bool, error) {
	payload, _, index, state, err := s.read(ctx, key, false)
	if err != nil || state != stAlive || !bytes.Equal(payload, old) {
		return false, err
	}
	return s.cas(ctx, key, value, expiryAt(ttl), index)
}
func (s *Store) CompareAndDelete(ctx context.Context, key string, old []byte) (bool, error) {
	payload, _, index, state, err := s.read(ctx, key, false)
	if err != nil || state != stAlive || !bytes.Equal(payload, old) {
		return false, err
	}
	return s.kv.DeleteCAS(ctx, s.k(key), index)
}
