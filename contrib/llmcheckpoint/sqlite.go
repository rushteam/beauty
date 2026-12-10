// Package llmcheckpoint 为 llm/agent CheckpointStore 提供 SQLite / Redis 持久化。
// 独立模块——不拖重 llm 零依赖核心;用什么才引什么。
package llmcheckpoint

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/llm/agent/checkpoint"
	_ "modernc.org/sqlite"
)

// SQLiteStore 持久化 RunSnapshot 与 checkpoint 事件日志。
type SQLiteStore struct {
	db    *sql.DB
	maxWF int // 每个 run 保留的工作流检查点数,<=0 不限
}

// SQLiteOption 配置 SQLiteStore。
type SQLiteOption func(*SQLiteStore)

// WithSQLiteMaxWorkflowCheckpoints 每个 run 只保留最近 n 个工作流检查点(<=0 不限)。
func WithSQLiteMaxWorkflowCheckpoints(n int) SQLiteOption {
	return func(s *SQLiteStore) { s.maxWF = n }
}

// NewSQLite 打开/创建 path 处的 sqlite 库并建表。path 可用 ":memory:" 做测试。
func NewSQLite(path string, opts ...SQLiteOption) (*SQLiteStore, error) {
	if path == "" {
		return nil, fmt.Errorf("llmcheckpoint: empty sqlite path")
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`
CREATE TABLE IF NOT EXISTS run_snapshots (
  id TEXT PRIMARY KEY,
  snapshot BLOB NOT NULL,
  updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS run_events (
  id TEXT PRIMARY KEY,
  events BLOB NOT NULL
);
CREATE TABLE IF NOT EXISTS run_leases (
  id TEXT PRIMARY KEY,
  token TEXT NOT NULL,
  expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS run_lease_cancels (
  id TEXT PRIMARY KEY,
  token TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS workflow_checkpoints (
  seq INTEGER PRIMARY KEY AUTOINCREMENT,
  run_id TEXT NOT NULL,
  data BLOB NOT NULL
);
CREATE INDEX IF NOT EXISTS workflow_checkpoints_run ON workflow_checkpoints(run_id, seq)`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("llmcheckpoint: migrate: %w", err)
	}
	st := &SQLiteStore{db: db}
	for _, o := range opts {
		o(st)
	}
	return st, nil
}

// Close 关闭底层 DB。
func (s *SQLiteStore) Close() error { return s.db.Close() }

// Save 实现 agent.RunStore。
func (s *SQLiteStore) Save(ctx context.Context, id string, snap *agent.RunSnapshot) error {
	if id == "" || snap == nil {
		return fmt.Errorf("llmcheckpoint: Save requires id and snapshot")
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
INSERT INTO run_snapshots(id, snapshot, updated_at) VALUES(?,?,strftime('%s','now'))
ON CONFLICT(id) DO UPDATE SET snapshot=excluded.snapshot, updated_at=strftime('%s','now')
`, id, raw)
	return err
}

// Load 实现 agent.RunStore。
func (s *SQLiteStore) Load(ctx context.Context, id string) (*agent.RunSnapshot, error) {
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT snapshot FROM run_snapshots WHERE id=?`, id).Scan(&raw)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var snap agent.RunSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return nil, fmt.Errorf("llmcheckpoint: decode snapshot: %w", err)
	}
	return &snap, nil
}

// Delete 删除暂停快照;事件日志保留供 UI 回放。
func (s *SQLiteStore) Delete(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM run_snapshots WHERE id=?`, id)
	return err
}

// Claim 实现 agent.RunCoordinator。条件 UPSERT 只在旧租约过期时接管。
func (s *SQLiteStore) Claim(ctx context.Context, runID, _ string, ttl time.Duration) (agent.RunLease, error) {
	if runID == "" || ttl <= 0 {
		return agent.RunLease{}, fmt.Errorf("llmcheckpoint: claim requires runID and positive ttl")
	}
	token, err := redisLeaseToken()
	if err != nil {
		return agent.RunLease{}, err
	}
	now := time.Now()
	expires := now.Add(ttl)
	result, err := s.db.ExecContext(ctx, `
INSERT INTO run_leases(id, token, expires_at) VALUES(?,?,?)
ON CONFLICT(id) DO UPDATE SET token=excluded.token, expires_at=excluded.expires_at
WHERE run_leases.expires_at <= ?
`, runID, token, expires.UnixMilli(), now.UnixMilli())
	if err != nil {
		return agent.RunLease{}, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return agent.RunLease{}, err
	}
	if affected == 0 {
		return agent.RunLease{}, agent.ErrRunClaimed
	}
	return agent.RunLease{Token: token, ExpiresAt: expires}, nil
}

// Renew 实现 agent.RunCoordinator。
func (s *SQLiteStore) Renew(ctx context.Context, runID string, lease agent.RunLease, ttl time.Duration) (agent.RunLease, error) {
	if runID == "" || lease.Token == "" || ttl <= 0 {
		return agent.RunLease{}, agent.ErrLeaseLost
	}
	now := time.Now()
	expires := now.Add(ttl)
	result, err := s.db.ExecContext(ctx, `
UPDATE run_leases SET expires_at=?
WHERE id=? AND token=? AND expires_at > ?
`, expires.UnixMilli(), runID, lease.Token, now.UnixMilli())
	if err != nil {
		return agent.RunLease{}, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return agent.RunLease{}, err
	}
	if affected == 0 {
		return agent.RunLease{}, agent.ErrLeaseLost
	}
	var cancel int
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM run_lease_cancels WHERE id=? AND token=?`, runID, lease.Token).Scan(&cancel)
	if err != nil {
		return agent.RunLease{}, err
	}
	return agent.RunLease{Token: lease.Token, ExpiresAt: expires, CancelRequested: cancel > 0}, nil
}

// RequestCancel 实现 agent.RunCanceler。取消标记绑定当前租约的 token,
// 租约被接管后旧标记自然失效。
func (s *SQLiteStore) RequestCancel(ctx context.Context, runID string) error {
	result, err := s.db.ExecContext(ctx, `
INSERT OR REPLACE INTO run_lease_cancels(id, token)
SELECT id, token FROM run_leases WHERE id=? AND expires_at > ?
`, runID, time.Now().UnixMilli())
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return agent.ErrLeaseLost
	}
	return nil
}

// Release 实现 agent.RunCoordinator。
func (s *SQLiteStore) Release(ctx context.Context, runID string, lease agent.RunLease) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM run_lease_cancels WHERE id=? AND token=?`, runID, lease.Token); err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, `DELETE FROM run_leases WHERE id=? AND token=?`, runID, lease.Token)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return agent.ErrLeaseLost
	}
	return nil
}

// AppendEvents 实现 checkpoint.EventLog。
func (s *SQLiteStore) AppendEvents(ctx context.Context, runID string, events ...checkpoint.Event) error {
	_, err := s.AppendSequenced(ctx, runID, events...)
	return err
}

// AppendSequenced 用单条 SQLite 写入追加并分配序号。
func (s *SQLiteStore) AppendSequenced(ctx context.Context, runID string, events ...checkpoint.Event) (int, error) {
	if len(events) == 0 {
		return s.EventCount(ctx, runID)
	}
	raw, err := json.Marshal(events)
	if err != nil {
		return 0, err
	}
	var sequence int
	err = s.db.QueryRowContext(ctx, `
INSERT INTO run_events(id, events) VALUES(?,?)
ON CONFLICT(id) DO UPDATE SET events=CASE
  WHEN json_array_length(CAST(run_events.events AS TEXT)) = 0 THEN excluded.events
  ELSE substr(rtrim(CAST(run_events.events AS TEXT), char(9,10,13,32)), 1,
    length(rtrim(CAST(run_events.events AS TEXT), char(9,10,13,32))) - 1) || ',' || substr(CAST(excluded.events AS TEXT), 2)
END
RETURNING json_array_length(CAST(events AS TEXT))
`, runID, raw).Scan(&sequence)
	return sequence, err
}

// LoadEvents 实现 checkpoint.EventLog。
func (s *SQLiteStore) LoadEvents(ctx context.Context, runID string) ([]checkpoint.Event, error) {
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT events FROM run_events WHERE id=?`, runID).Scan(&raw)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var events []checkpoint.Event
	if err := json.Unmarshal(raw, &events); err != nil {
		return nil, fmt.Errorf("llmcheckpoint: decode events: %w", err)
	}
	return events, nil
}

// LoadEventPage 只将一页事件从 SQLite 读入 Go，同一查询返回日志尾位置。
func (s *SQLiteStore) LoadEventPage(ctx context.Context, runID string, after, limit int) (checkpoint.EventPage, error) {
	if after < 0 || limit < 1 {
		return checkpoint.EventPage{}, checkpoint.ErrEventCursor
	}
	var total int
	var tail sql.NullString
	var raw []byte
	err := s.db.QueryRowContext(ctx, `
SELECT json_array_length(data), json_extract(data, '$[#-1].type'),
  (SELECT json_group_array(json(value)) FROM
    (SELECT value FROM json_each(data) WHERE key >= ? ORDER BY key LIMIT ?))
FROM (SELECT CAST(events AS TEXT) AS data FROM run_events WHERE id=?)
`, after, limit, runID).Scan(&total, &tail, &raw)
	if err != nil && err != sql.ErrNoRows {
		return checkpoint.EventPage{}, err
	}
	if after > total {
		return checkpoint.EventPage{}, checkpoint.ErrEventCursor
	}
	page := checkpoint.EventPage{Events: []checkpoint.Event{}, Cursor: after, Tail: checkpoint.Type(tail.String)}
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &page.Events); err != nil {
			return checkpoint.EventPage{}, err
		}
	}
	for i := range page.Events {
		page.Events[i].Sequence = after + i + 1
	}
	page.Cursor += len(page.Events)
	page.HasMore = page.Cursor < total
	return page, nil
}

// EventCount 实现 checkpoint.EventLog。
func (s *SQLiteStore) EventCount(ctx context.Context, runID string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT json_array_length(CAST(events AS TEXT)) FROM run_events WHERE id=?`, runID).Scan(&count)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return count, err
}

var (
	_ agent.CheckpointStore = (*SQLiteStore)(nil)
	_ agent.RunCoordinator  = (*SQLiteStore)(nil)
	_ agent.RunCanceler     = (*SQLiteStore)(nil)
)
