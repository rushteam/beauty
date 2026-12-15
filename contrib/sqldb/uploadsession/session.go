// Package uploadsession 管理直传会话的持久状态，同步确认与过期回收。对象存储操作由调用方注入。
package uploadsession

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Schema 可交给迁移工具执行。支持 SQLite 和 PostgreSQL。
const Schema = `
CREATE TABLE IF NOT EXISTS beauty_upload_sessions (
	scope TEXT NOT NULL,
	session_id TEXT NOT NULL,
	object_key TEXT NOT NULL,
	expires_at BIGINT NOT NULL,
	data BYTEA,
	status TEXT NOT NULL,
	PRIMARY KEY (scope, session_id),
	UNIQUE (scope, object_key)
);
CREATE INDEX IF NOT EXISTS beauty_upload_expiry
	ON beauty_upload_sessions (scope, status, expires_at, session_id);
`

var (
	// ErrNotFound 表示会话不存在。
	ErrNotFound = errors.New("uploadsession: session not found")
	// ErrExpired 表示确认窗口已关闭。
	ErrExpired = errors.New("uploadsession: session expired")
	// ErrExists 表示会话 ID 或对象 key 已被占用。
	ErrExists = errors.New("uploadsession: session ID or key already exists")
)

// Status 是持久化状态。Pending 会话的有效期由 ExpiresAt 决定。
type Status string

const (
	Pending   Status = "pending"
	Confirmed Status = "confirmed"
	Cleaned   Status = "cleaned"
)

// Session 包含会话的稳定标识、独占对象 key、截止时间及调用方数据。
type Session struct {
	ID        string
	Key       string
	ExpiresAt time.Time
	Data      []byte
	Status    Status
}

// Store 管理一个存储命名空间内的上传会话。db 应连接写库。
type Store struct {
	db    *sql.DB
	scope string
}

// New 使用已迁移的数据库打开命名空间。同一对象命名空间应使用同一个 scope。
func New(db *sql.DB, scope string) (*Store, error) {
	if db == nil || scope == "" {
		return nil, errors.New("uploadsession: database and scope are required")
	}
	return &Store{db: db, scope: scope}, nil
}

// Create 在发出上传凭证前登记会话。对象 key 须由该会话独占。
func (s *Store) Create(ctx context.Context, session Session) error {
	if session.ID == "" || session.Key == "" || session.ExpiresAt.UnixMicro() <= time.Now().UnixMicro() {
		return errors.New("uploadsession: ID, key and future expiry are required")
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO beauty_upload_sessions
		(scope, session_id, object_key, expires_at, data, status)
		VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT DO NOTHING`,
		s.scope, session.ID, session.Key, session.ExpiresAt.UnixMicro(), session.Data, Pending)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return ErrExists
	}
	return err
}

// Get 读取会话。调用方可使用 Data 完成权限检查或恢复上传。
func (s *Store) Get(ctx context.Context, id string) (Session, error) {
	row := s.db.QueryRowContext(ctx, `SELECT object_key, expires_at, data, status
		FROM beauty_upload_sessions WHERE scope = $1 AND session_id = $2`, s.scope, id)
	return readSession(id, row)
}

// Confirm 在持有会话写锁时运行 verify，例如通过 Stat 核验对象大小。
// publish 可选，与确认状态在同一事务内提交，可登记资源或加入 SQL 队列。
// verify 应使用有界的上下文且没有持久副作用。publish 的数据库访问必须使用传入的 tx。
// 已确认的会话直接返回，重复调用不会再次执行回调。
func (s *Store) Confirm(ctx context.Context, id string, verify func(context.Context, Session) error, publish func(context.Context, *sql.Tx, Session) error) (Session, error) {
	if verify == nil {
		return Session{}, errors.New("uploadsession: verification callback is required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Session{}, err
	}
	defer tx.Rollback()
	session, err := s.lock(ctx, tx, id)
	if err != nil {
		return Session{}, err
	}
	if session.Status == Confirmed {
		return session, nil
	}
	if session.Status != Pending || !time.Now().Before(session.ExpiresAt) {
		return Session{}, ErrExpired
	}
	if err := verify(ctx, session); err != nil {
		return Session{}, err
	}
	if publish != nil {
		if err := publish(ctx, tx, session); err != nil {
			return Session{}, err
		}
	}
	if err := s.setStatus(ctx, tx, id, Confirmed); err != nil {
		return Session{}, err
	}
	if err := tx.Commit(); err != nil {
		return Session{}, err
	}
	session.Status = Confirmed
	return session, nil
}

// ExpiredIDs 列出截至 cutoff 的未确认会话，按 ID 分页，after 为空时从头扫描。
// 调用方可用最后一个 ID 继续本轮扫描，下轮重新从头开始以重试失败条目。
func (s *Store) ExpiredIDs(ctx context.Context, cutoff time.Time, after string, limit int) ([]string, error) {
	if cutoff.IsZero() || cutoff.After(time.Now()) || limit < 1 {
		return nil, errors.New("uploadsession: past cutoff and positive page size are required")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT session_id FROM beauty_upload_sessions
		WHERE scope = $1 AND status = $2 AND expires_at <= $3 AND session_id > $4
		ORDER BY session_id LIMIT $5`, s.scope, Pending, cutoff.UnixMicro(), after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// Cleanup 锁住并重新检查会话，调用 remove 后提交已回收状态。
// remove 须幂等，存储清理成功后数据库提交仍可能失败。返回 false 表示会话无需回收。
func (s *Store) Cleanup(ctx context.Context, id string, cutoff time.Time, remove func(context.Context, Session) error) (bool, error) {
	if cutoff.IsZero() || cutoff.After(time.Now()) || remove == nil {
		return false, errors.New("uploadsession: past cutoff and cleanup callback are required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	session, err := s.lock(ctx, tx, id)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if session.Status != Pending || session.ExpiresAt.After(cutoff) {
		return false, nil
	}
	if err := remove(ctx, session); err != nil {
		return false, err
	}
	if err := s.setStatus(ctx, tx, id, Cleaned); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Store) lock(ctx context.Context, tx *sql.Tx, id string) (Session, error) {
	row := tx.QueryRowContext(ctx, `UPDATE beauty_upload_sessions SET status = status
		WHERE scope = $1 AND session_id = $2 RETURNING object_key, expires_at, data, status`, s.scope, id)
	return readSession(id, row)
}

func (s *Store) setStatus(ctx context.Context, tx *sql.Tx, id string, status Status) error {
	_, err := tx.ExecContext(ctx, `UPDATE beauty_upload_sessions SET status = $1 WHERE scope = $2 AND session_id = $3`,
		status, s.scope, id)
	return err
}

func readSession(id string, row *sql.Row) (Session, error) {
	session := Session{ID: id}
	var expiry int64
	err := row.Scan(&session.Key, &expiry, &session.Data, &session.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNotFound
	}
	if err != nil {
		return Session{}, err
	}
	session.ExpiresAt = time.UnixMicro(expiry).UTC()
	return session, nil
}
