// Package grant 提供可撤销、限时的不透明授权令牌。调用方解释令牌关联的数据并决定允许的操作。
// 使用令牌换取其他凭证时，调用方可通过 Value.ExpiresAt 限制派生凭证的有效期。
package grant

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

// ErrInvalid 表示令牌格式错误、不存在、过期或已撤销。
var ErrInvalid = errors.New("grant: invalid token")

// Store 是授权令牌所需的最小存储接口。兼容 kvstore.Store。
type Store interface {
	Get(context.Context, string) ([]byte, bool, error)
	SetNX(context.Context, string, []byte, time.Duration) (bool, error)
	Delete(context.Context, string) error
}

// Value 是令牌对应的数据与有效期。Data 的编码由调用方约定。
type Value struct {
	Data      []byte
	ExpiresAt time.Time
}

// Manager 使用共享存储管理授权令牌。按 Store 的一致性语义执行检查与撤销。
type Manager struct {
	store Store
}

// New 使用给定的存储构造 Manager。跨实例使用时传入共享存储。
func New(store Store) *Manager { return &Manager{store: store} }

// Issue 签发有效期为 ttl 的令牌。存储键仅包含令牌摘要。
func (m *Manager) Issue(ctx context.Context, data []byte, ttl time.Duration) (string, error) {
	if ttl <= 0 {
		return "", errors.New("grant: TTL must be positive")
	}
	payload, err := json.Marshal(Value{Data: data, ExpiresAt: time.Now().Add(ttl)})
	if err != nil {
		return "", err
	}
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		var secret [32]byte
		rand.Read(secret[:])
		token := base64.RawURLEncoding.EncodeToString(secret[:])
		ok, err := m.store.SetNX(ctx, storageKey(secret[:]), payload, ttl)
		if err != nil {
			return "", err
		}
		if ok {
			return token, nil
		}
	}
}

// Lookup 检查令牌并读取关联数据。存储错误原样返回。
func (m *Manager) Lookup(ctx context.Context, token string) (Value, error) {
	key, err := tokenKey(token)
	if err != nil {
		return Value{}, err
	}
	raw, ok, err := m.store.Get(ctx, key)
	if err != nil {
		return Value{}, err
	}
	if !ok {
		return Value{}, ErrInvalid
	}
	var value Value
	if err := json.Unmarshal(raw, &value); err != nil {
		return Value{}, err
	}
	if !time.Now().Before(value.ExpiresAt) {
		return Value{}, ErrInvalid
	}
	return value, nil
}

// Revoke 删除令牌。重复撤销同一令牌是幂等的。
func (m *Manager) Revoke(ctx context.Context, token string) error {
	key, err := tokenKey(token)
	if err != nil {
		return err
	}
	return m.store.Delete(ctx, key)
}

func tokenKey(token string) (string, error) {
	var secret [32]byte
	if len(token) != base64.RawURLEncoding.EncodedLen(len(secret)) {
		return "", ErrInvalid
	}
	n, err := base64.RawURLEncoding.Strict().Decode(secret[:], []byte(token))
	if err != nil || n != len(secret) {
		return "", ErrInvalid
	}
	return storageKey(secret[:]), nil
}

func storageKey(secret []byte) string {
	hash := sha256.Sum256(secret)
	return "grant:" + hex.EncodeToString(hash[:])
}
