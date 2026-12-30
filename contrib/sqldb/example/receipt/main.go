// 同一 SQL 事务内写入变更和回执。运行 go run .，无需外部数据库。
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE counters (scope TEXT PRIMARY KEY, value INTEGER NOT NULL);
CREATE TABLE receipts (
    scope TEXT NOT NULL, request_id TEXT NOT NULL,
    delta INTEGER NOT NULL, result INTEGER,
    PRIMARY KEY (scope, request_id)
);`

var errConflict = errors.New("request ID reused with different input")

// apply 在调用方事务内执行一次加法。这里唯一影响结果的输入是 delta，
// 直接存原值作为请求指纹。调用方必须在任何错误时回滚。
func apply(ctx context.Context, tx *sql.Tx, scope, id string, delta int64) (value int64, replay bool, err error) {
	if scope == "" || id == "" {
		return 0, false, errors.New("scope and request ID are required")
	}
	// 先抢占唯一键，避免“先查、再写”的并发窗口。
	res, err := tx.ExecContext(ctx, `INSERT INTO receipts(scope, request_id, delta)
		VALUES ($1,$2,$3) ON CONFLICT(scope, request_id) DO NOTHING`, scope, id, delta)
	if err != nil {
		return 0, false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, false, err
	}
	if n == 0 {
		var original int64
		err = tx.QueryRowContext(ctx, `SELECT delta, result FROM receipts
			WHERE scope=$1 AND request_id=$2`, scope, id).Scan(&original, &value)
		if err != nil {
			return 0, false, err
		}
		if original != delta {
			return 0, false, errConflict
		}
		return value, true, nil
	}

	err = tx.QueryRowContext(ctx, `INSERT INTO counters(scope, value) VALUES ($1,$2)
		ON CONFLICT(scope) DO UPDATE SET value=counters.value+excluded.value
		RETURNING value`, scope, delta).Scan(&value)
	if err != nil {
		return 0, false, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE receipts SET result=$3 WHERE scope=$1 AND request_id=$2`, scope, id, value)
	return value, false, err
}

func increment(ctx context.Context, db *sql.DB, scope, id string, delta int64) (int64, bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()
	value, replay, err := apply(ctx, tx, scope, id, delta)
	if err != nil {
		return 0, false, err
	}
	// 提交结果未知时不能提前确认。下次使用相同键和输入重试。
	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return value, replay, nil
}

func main() {
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, schema); err != nil {
		log.Fatal(err)
	}
	for _, id := range []string{"a", "b", "a"} {
		value, replay, err := increment(ctx, db, "demo", id, 5)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("id=%s result=%d replay=%v\n", id, value, replay)
	}
}
