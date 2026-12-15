// Package changefeed 提供可加入 SQL 事务的增量日志。调用方定义流边界、数据编码与保留周期。
package changefeed

import (
	"context"
	"database/sql"
	"errors"
)

// Schema 可交给迁移工具执行。支持 SQLite 和 PostgreSQL。
const Schema = `
CREATE TABLE IF NOT EXISTS beauty_changefeed_streams (
	stream_id TEXT PRIMARY KEY NOT NULL,
	head BIGINT NOT NULL,
	floor BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS beauty_changefeed_events (
	stream_id TEXT NOT NULL,
	revision BIGINT NOT NULL,
	item_key TEXT NOT NULL,
	deleted BOOLEAN NOT NULL,
	payload BYTEA,
	PRIMARY KEY (stream_id, revision)
);
`

var (
	// ErrCursorExpired 表示该游标之后的部分变更已被裁剪，客户端需要重建快照。
	ErrCursorExpired = errors.New("changefeed: cursor expired")
	// ErrInvalidCursor 表示游标不在该流的有效范围内。
	ErrInvalidCursor = errors.New("changefeed: invalid cursor")
)

// Feed 使用写库记录及读取变更，避免读副本延迟影响游标判断。
type Feed struct{ db *sql.DB }

// New 使用已迁移的数据库打开日志。
func New(db *sql.DB) *Feed { return &Feed{db: db} }

// Change 是一条变更。Deleted 表示删除标记，Payload 由调用方定义。
type Change struct {
	Key     string
	Deleted bool
	Payload []byte
}

// Record 带有流内单调递增的版本号。
type Record struct {
	Revision int64
	Change
}

// Page 是从游标之后读取的一页。处理完成后提交 Next 作为新的游标。
type Page struct {
	Records []Record
	Next    int64
	Head    int64
}

// Append 在调用方事务内记录变更。流元数据行将写入串行化，防止按游标读取时漏掉晚提交的记录。
// Append 失败时调用方须回滚事务。
func (f *Feed) Append(ctx context.Context, tx *sql.Tx, stream string, change Change) (int64, error) {
	if tx == nil || stream == "" || change.Key == "" {
		return 0, errors.New("changefeed: transaction, stream and key are required")
	}
	var revision int64
	err := tx.QueryRowContext(ctx, `INSERT INTO beauty_changefeed_streams (stream_id, head, floor)
		VALUES ($1, 1, 0) ON CONFLICT (stream_id) DO UPDATE SET head = beauty_changefeed_streams.head + 1
		RETURNING head`, stream).Scan(&revision)
	if err != nil {
		return 0, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO beauty_changefeed_events
		(stream_id, revision, item_key, deleted, payload) VALUES ($1, $2, $3, $4, $5)`,
		stream, revision, change.Key, change.Deleted, change.Payload)
	if err != nil {
		return 0, err
	}
	return revision, nil
}

// Head 返回当前流的最新版本。需要生成一致快照时，在读取快照的同一个可重复读事务中调用。
func (f *Feed) Head(ctx context.Context, tx *sql.Tx, stream string) (int64, error) {
	if stream == "" {
		return 0, errors.New("changefeed: stream is required")
	}
	query := f.db.QueryRowContext
	if tx != nil {
		query = tx.QueryRowContext
	}
	var head int64
	err := query(ctx, `SELECT head FROM beauty_changefeed_streams WHERE stream_id = $1`, stream).Scan(&head)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return head, err
}

// Read 原子地读取保留边界和一页记录。初始游标为零。
func (f *Feed) Read(ctx context.Context, stream string, after int64, limit int) (Page, error) {
	if stream == "" || limit < 1 {
		return Page{}, errors.New("changefeed: stream and positive limit are required")
	}
	if after < 0 {
		return Page{}, ErrInvalidCursor
	}
	rows, err := f.db.QueryContext(ctx, `SELECT s.head, s.floor, e.revision, e.item_key, e.deleted, e.payload
		FROM beauty_changefeed_streams s LEFT JOIN beauty_changefeed_events e
			ON e.stream_id = s.stream_id AND s.floor <= $1 AND e.revision > $1
		WHERE s.stream_id = $2 ORDER BY e.revision LIMIT $3`, after, stream, limit)
	if err != nil {
		return Page{}, err
	}
	defer rows.Close()
	page := Page{Next: after}
	for rows.Next() {
		var floor int64
		var revision sql.NullInt64
		var key sql.NullString
		var deleted sql.NullBool
		var payload []byte
		if err := rows.Scan(&page.Head, &floor, &revision, &key, &deleted, &payload); err != nil {
			return Page{}, err
		}
		if after < floor {
			return Page{}, ErrCursorExpired
		}
		if revision.Valid {
			page.Records = append(page.Records, Record{
				Revision: revision.Int64,
				Change:   Change{Key: key.String, Deleted: deleted.Bool, Payload: payload},
			})
			page.Next = revision.Int64
		}
	}
	if err := rows.Err(); err != nil {
		return Page{}, err
	}
	if after > page.Head {
		return Page{}, ErrInvalidCursor
	}
	return page, nil
}

// Prune 删除 through 及以前的记录，不会裁剪尚未生成的版本。
func (f *Feed) Prune(ctx context.Context, stream string, through int64) error {
	if stream == "" || through < 0 {
		return errors.New("changefeed: stream and non-negative prune boundary are required")
	}
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var floor int64
	err = tx.QueryRowContext(ctx, `UPDATE beauty_changefeed_streams
		SET floor = CASE WHEN $1 > head THEN head ELSE $1 END
		WHERE stream_id = $2 AND floor < $1 RETURNING floor`, through, stream).Scan(&floor)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM beauty_changefeed_events WHERE stream_id = $1 AND revision <= $2`, stream, floor); err != nil {
		return err
	}
	return tx.Commit()
}
