package llmcheckpoint

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/llm/agent/checkpoint"
)

// RedisStore 用 Redis STRING 存 RunSnapshot 与事件 JSON。
type RedisStore struct {
	rdb    redis.UniversalClient
	prefix string
	ttl    time.Duration
	maxWF  int // 每个 run 保留的工作流检查点数,<=0 不限
}

// RedisOption 配置 RedisStore。
type RedisOption func(*RedisStore)

// WithKeyPrefix 设置 key 前缀(默认 "beauty:llm:checkpoint:")。
func WithKeyPrefix(p string) RedisOption {
	return func(s *RedisStore) { s.prefix = p }
}

// WithTTL 设置 TTL(<=0 不过期)。
func WithTTL(d time.Duration) RedisOption {
	return func(s *RedisStore) { s.ttl = d }
}

// WithMaxWorkflowCheckpoints 每个 run 只保留最近 n 个工作流检查点(<=0 不限),见 workflow.CheckpointStore。
func WithMaxWorkflowCheckpoints(n int) RedisOption {
	return func(s *RedisStore) { s.maxWF = n }
}

// NewRedis 用已有 go-redis 客户端创建 CheckpointStore。
func NewRedis(rdb redis.UniversalClient, opts ...RedisOption) (*RedisStore, error) {
	if rdb == nil {
		return nil, fmt.Errorf("llmcheckpoint: nil redis client")
	}
	s := &RedisStore{rdb: rdb, prefix: "beauty:llm:checkpoint:"}
	for _, o := range opts {
		o(s)
	}
	return s, nil
}

func (s *RedisStore) snapKey(id string) (string, error) {
	safe, err := sanitizeRunID(id)
	if err != nil {
		return "", err
	}
	return s.prefix + safe, nil
}

func (s *RedisStore) eventsKey(id string) (string, error) {
	safe, err := sanitizeRunID(id)
	if err != nil {
		return "", err
	}
	return s.prefix + safe + ":events", nil
}

func (s *RedisStore) leaseKey(id string) (string, error) {
	safe, err := sanitizeRunID(id)
	if err != nil {
		return "", err
	}
	return s.prefix + safe + ":lease", nil
}

func sanitizeRunID(id string) (string, error) {
	if id == "" {
		return "", fmt.Errorf("llmcheckpoint: empty run id")
	}
	for _, r := range id {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '.' || r == '_' || r == '-'
		if !ok {
			return "", fmt.Errorf("llmcheckpoint: invalid run id %q", id)
		}
	}
	if strings.Contains(id, "..") {
		return "", fmt.Errorf("llmcheckpoint: invalid run id %q", id)
	}
	return id, nil
}

// Save 实现 agent.RunStore。
func (s *RedisStore) Save(ctx context.Context, id string, snap *agent.RunSnapshot) error {
	if id == "" || snap == nil {
		return fmt.Errorf("llmcheckpoint: Save requires id and snapshot")
	}
	key, err := s.snapKey(id)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	return s.rdb.Set(ctx, key, raw, s.ttl).Err()
}

// Load 实现 agent.RunStore。
func (s *RedisStore) Load(ctx context.Context, id string) (*agent.RunSnapshot, error) {
	key, err := s.snapKey(id)
	if err != nil {
		return nil, err
	}
	b, err := s.rdb.Get(ctx, key).Bytes()
	if err == redis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var snap agent.RunSnapshot
	if err := json.Unmarshal(b, &snap); err != nil {
		return nil, fmt.Errorf("llmcheckpoint: decode snapshot: %w", err)
	}
	return &snap, nil
}

// Delete 删除暂停快照;事件日志保留。
func (s *RedisStore) Delete(ctx context.Context, id string) error {
	key, err := s.snapKey(id)
	if err != nil {
		return err
	}
	return s.rdb.Del(ctx, key).Err()
}

// Claim 实现 agent.RunCoordinator。SET NX PX 让多个副本只允许一个恢复同一 run。
func (s *RedisStore) Claim(ctx context.Context, runID, _ string, ttl time.Duration) (agent.RunLease, error) {
	if ttl <= 0 {
		return agent.RunLease{}, fmt.Errorf("llmcheckpoint: claim requires positive ttl")
	}
	key, err := s.leaseKey(runID)
	if err != nil {
		return agent.RunLease{}, err
	}
	token, err := redisLeaseToken()
	if err != nil {
		return agent.RunLease{}, err
	}
	ok, err := s.rdb.SetNX(ctx, key, token, ttl).Result()
	if err != nil {
		return agent.RunLease{}, err
	}
	if !ok {
		return agent.RunLease{}, agent.ErrRunClaimed
	}
	return agent.RunLease{Token: token, ExpiresAt: time.Now().Add(ttl)}, nil
}

// Renew 只有 token 仍匹配时才延长租约。
func (s *RedisStore) Renew(ctx context.Context, runID string, lease agent.RunLease, ttl time.Duration) (agent.RunLease, error) {
	if ttl <= 0 || lease.Token == "" {
		return agent.RunLease{}, agent.ErrLeaseLost
	}
	key, err := s.leaseKey(runID)
	if err != nil {
		return agent.RunLease{}, err
	}
	// 返回 0 = 租约已丢失;1 = 已续约;2 = 已续约且被请求取消。
	const script = `local v = redis.call("GET", KEYS[1])
if v == ARGV[1] then redis.call("PEXPIRE", KEYS[1], ARGV[2]) return 1 end
if v == ARGV[1] .. ARGV[3] then redis.call("PEXPIRE", KEYS[1], ARGV[2]) return 2 end
return 0`
	ok, err := s.rdb.Eval(ctx, script, []string{key}, lease.Token, ttl.Milliseconds(), leaseCancelSuffix).Int()
	if err != nil {
		return agent.RunLease{}, err
	}
	if ok == 0 {
		return agent.RunLease{}, agent.ErrLeaseLost
	}
	return agent.RunLease{Token: lease.Token, ExpiresAt: time.Now().Add(ttl), CancelRequested: ok == 2}, nil
}

// leaseCancelSuffix 追加在租约值(token)之后表示已请求取消。标记与租约同 key,
// 兼容 Redis Cluster,且随租约过期或被接管一起失效。
const leaseCancelSuffix = ":cancel"

// RequestCancel 实现 agent.RunCanceler。
func (s *RedisStore) RequestCancel(ctx context.Context, runID string) error {
	key, err := s.leaseKey(runID)
	if err != nil {
		return err
	}
	const script = `local v = redis.call("GET", KEYS[1])
if not v then return 0 end
local ttl = redis.call("PTTL", KEYS[1])
if ttl <= 0 then return 0 end
if string.sub(v, -string.len(ARGV[1])) ~= ARGV[1] then
  redis.call("SET", KEYS[1], v .. ARGV[1], "PX", ttl)
end
return 1`
	ok, err := s.rdb.Eval(ctx, script, []string{key}, leaseCancelSuffix).Int()
	if err != nil {
		return err
	}
	if ok == 0 {
		return agent.ErrLeaseLost
	}
	return nil
}

// Release 只删除自己持有的租约(含取消标记)。
func (s *RedisStore) Release(ctx context.Context, runID string, lease agent.RunLease) error {
	key, err := s.leaseKey(runID)
	if err != nil {
		return err
	}
	const script = `local v = redis.call("GET", KEYS[1])
if v == ARGV[1] or v == ARGV[1] .. ARGV[2] then return redis.call("DEL", KEYS[1]) end
return 0`
	ok, err := s.rdb.Eval(ctx, script, []string{key}, lease.Token, leaseCancelSuffix).Int()
	if err != nil {
		return err
	}
	if ok == 0 {
		return agent.ErrLeaseLost
	}
	return nil
}

func redisLeaseToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("llmcheckpoint: lease token: %w", err)
	}
	return fmt.Sprintf("%x", b[:]), nil
}

// AppendEvents 实现 checkpoint.EventLog。
func (s *RedisStore) AppendEvents(ctx context.Context, runID string, events ...checkpoint.Event) error {
	_, err := s.AppendSequenced(ctx, runID, events...)
	return err
}

var appendEventsScript = redis.NewScript(`
local old = redis.call("GET", KEYS[1])
local count = tonumber(ARGV[2])
local data = ARGV[1]
if old then
    local previous = #cjson.decode(old)
    count = count + previous
    if previous > 0 then
        old = string.gsub(old, "%s+$", "")
        data = string.sub(old, 1, -2) .. "," .. string.sub(data, 2)
    end
end
if tonumber(ARGV[3]) > 0 then
    redis.call("PSETEX", KEYS[1], ARGV[3], data)
else
    redis.call("SET", KEYS[1], data)
end
return count
`)

// AppendSequenced 在同一个 Redis 操作中追加并分配序号。
func (s *RedisStore) AppendSequenced(ctx context.Context, runID string, events ...checkpoint.Event) (int, error) {
	if len(events) == 0 {
		return s.EventCount(ctx, runID)
	}
	key, err := s.eventsKey(runID)
	if err != nil {
		return 0, err
	}
	raw, err := json.Marshal(events)
	if err != nil {
		return 0, err
	}
	ttl := s.ttl.Milliseconds()
	if s.ttl > 0 && ttl == 0 {
		ttl = 1
	}
	return appendEventsScript.Run(ctx, s.rdb, []string{key}, string(raw), len(events), ttl).Int()
}

// LoadEvents 实现 checkpoint.EventLog。
func (s *RedisStore) LoadEvents(ctx context.Context, runID string) ([]checkpoint.Event, error) {
	key, err := s.eventsKey(runID)
	if err != nil {
		return nil, err
	}
	b, err := s.rdb.Get(ctx, key).Bytes()
	if err == redis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var events []checkpoint.Event
	if err := json.Unmarshal(b, &events); err != nil {
		return nil, fmt.Errorf("llmcheckpoint: decode events: %w", err)
	}
	return events, nil
}

// EventCount 实现 checkpoint.EventLog。
func (s *RedisStore) EventCount(ctx context.Context, runID string) (int, error) {
	events, err := s.LoadEvents(ctx, runID)
	if err != nil {
		return 0, err
	}
	return len(events), nil
}

var (
	_ agent.CheckpointStore = (*RedisStore)(nil)
	_ agent.RunCoordinator  = (*RedisStore)(nil)
	_ agent.RunCanceler     = (*RedisStore)(nil)
)
