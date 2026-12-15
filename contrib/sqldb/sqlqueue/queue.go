// Package sqlqueue 提供可加入 SQL 事务的持久任务队列。使用者控制轮询、重试和处理逻辑。
package sqlqueue

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"time"
)

// Schema 可交给迁移工具执行。支持 SQLite 和 PostgreSQL。
const Schema = `
CREATE TABLE IF NOT EXISTS beauty_sqlqueue_jobs (
	queue_name TEXT NOT NULL,
	job_id TEXT NOT NULL,
	payload BYTEA,
	available_at BIGINT NOT NULL,
	lease_token TEXT NOT NULL DEFAULT '',
	attempt BIGINT NOT NULL DEFAULT 0,
	PRIMARY KEY (queue_name, job_id)
);
CREATE INDEX IF NOT EXISTS beauty_sqlqueue_ready
	ON beauty_sqlqueue_jobs (queue_name, available_at, job_id);
`

var (
	// ErrEmpty 表示当前没有可认领的任务。
	ErrEmpty = errors.New("sqlqueue: no available job")
	// ErrLeaseLost 表示租约已过期、已结算或已被其他认领替代。
	ErrLeaseLost = errors.New("sqlqueue: lease lost")
)

// Queue 是指定名称的持久队列。db 应连接写库。
type Queue struct {
	db   *sql.DB
	name string
}

// New 使用已迁移的数据库打开命名队列。多个实例可以使用同一个队列名。
func New(db *sql.DB, name string) (*Queue, error) {
	if db == nil || name == "" {
		return nil, errors.New("sqlqueue: database and queue name are required")
	}
	return &Queue{db: db, name: name}, nil
}

// Job 包含调用方分配的 ID、任意字节和最早可认领时间。零值 ReadyAt 表示立即可认领。
type Job struct {
	ID      string
	Payload []byte
	ReadyAt time.Time
}

// Lease 标识一次认领。Token 每次认领都会改变。处理程序应按至少一次执行设计。
type Lease struct {
	ID        string
	Payload   []byte
	Attempt   int64
	Token     string
	ExpiresAt time.Time
}

// Enqueue 写入任务。tx 非 nil 时参与调用方事务。队列中已存在相同 ID 时返回 false。
func (q *Queue) Enqueue(ctx context.Context, tx *sql.Tx, job Job) (bool, error) {
	if job.ID == "" {
		return false, errors.New("sqlqueue: job ID is required")
	}
	ready := job.ReadyAt
	if ready.IsZero() {
		ready = time.Now()
	}
	exec := q.db.ExecContext
	if tx != nil {
		exec = tx.ExecContext
	}
	res, err := exec(ctx, `INSERT INTO beauty_sqlqueue_jobs (queue_name, job_id, payload, available_at)
		VALUES ($1, $2, $3, $4) ON CONFLICT (queue_name, job_id) DO NOTHING`,
		q.name, job.ID, job.Payload, ready.UnixMicro())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// Claim 原子认领一个就绪任务。租约到期后任务自动变得可认领。
func (q *Queue) Claim(ctx context.Context, duration time.Duration) (Lease, error) {
	if duration < time.Microsecond {
		return Lease{}, errors.New("sqlqueue: lease duration must be at least one microsecond")
	}
	now := time.Now()
	lease := Lease{Token: rand.Text(), ExpiresAt: now.Add(duration).Truncate(time.Microsecond)}
	err := q.db.QueryRowContext(ctx, `UPDATE beauty_sqlqueue_jobs
		SET lease_token = $1, available_at = $2, attempt = attempt + 1
		WHERE queue_name = $3 AND available_at <= $4 AND job_id = (
			SELECT job_id FROM beauty_sqlqueue_jobs WHERE queue_name = $3 AND available_at <= $4
			ORDER BY available_at, job_id LIMIT 1
		)
		RETURNING job_id, payload, attempt`, lease.Token, lease.ExpiresAt.UnixMicro(), q.name, now.UnixMicro()).
		Scan(&lease.ID, &lease.Payload, &lease.Attempt)
	if errors.Is(err, sql.ErrNoRows) {
		return Lease{}, ErrEmpty
	}
	if err != nil {
		return Lease{}, err
	}
	return lease, nil
}

// Ack 结算当前认领并移除任务。调用方也可以用它丢弃无需继续处理的任务。
func (q *Queue) Ack(ctx context.Context, lease Lease) error {
	res, err := q.db.ExecContext(ctx, `DELETE FROM beauty_sqlqueue_jobs
		WHERE queue_name = $1 AND job_id = $2 AND lease_token = $3 AND lease_token <> '' AND available_at > $4`,
		q.name, lease.ID, lease.Token, time.Now().UnixMicro())
	return checkLease(res, err)
}

// Retry 释放当前认领，将下次可认领时间设为 readyAt。零值表示立即重试。
func (q *Queue) Retry(ctx context.Context, lease Lease, readyAt time.Time) error {
	now := time.Now()
	if readyAt.IsZero() {
		readyAt = now
	}
	res, err := q.db.ExecContext(ctx, `UPDATE beauty_sqlqueue_jobs SET available_at = $1, lease_token = ''
		WHERE queue_name = $2 AND job_id = $3 AND lease_token = $4 AND lease_token <> '' AND available_at > $5`,
		readyAt.UnixMicro(), q.name, lease.ID, lease.Token, now.UnixMicro())
	return checkLease(res, err)
}

// Renew 将当前租约延长到至少从现在起 duration。返回实际租约截止时间。
func (q *Queue) Renew(ctx context.Context, lease Lease, duration time.Duration) (time.Time, error) {
	if duration < time.Microsecond {
		return time.Time{}, errors.New("sqlqueue: lease duration must be at least one microsecond")
	}
	now := time.Now()
	var expiry int64
	err := q.db.QueryRowContext(ctx, `UPDATE beauty_sqlqueue_jobs
		SET available_at = CASE WHEN available_at < $1 THEN $1 ELSE available_at END
		WHERE queue_name = $2 AND job_id = $3 AND lease_token = $4 AND lease_token <> '' AND available_at > $5
		RETURNING available_at`, now.Add(duration).UnixMicro(), q.name, lease.ID, lease.Token, now.UnixMicro()).Scan(&expiry)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, ErrLeaseLost
	}
	if err != nil {
		return time.Time{}, err
	}
	return time.UnixMicro(expiry).UTC(), nil
}

func checkLease(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return ErrLeaseLost
	}
	return err
}
