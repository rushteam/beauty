package main

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// 模拟接收方按事件 ID 去重。这里接收方唯一的效果就是插入一行。
type receiver struct {
	db         *sql.DB
	deliveries int
}

func (r *receiver) Publish(ctx context.Context, m Message) error {
	r.deliveries++
	_, err := r.db.ExecContext(ctx, `INSERT INTO effects(topic, event_id, payload)
		VALUES (?,?,?) ON CONFLICT(topic,event_id) DO NOTHING`, m.Topic, m.Key, m.Payload)
	return err
}

func TestRecoveryAfterPublishBeforeDelete(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "outbox.db")
	open := func() *sql.DB {
		t.Helper()
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	db := open()
	if _, err := db.ExecContext(ctx, outboxSchema+`;
		CREATE TABLE effects(topic TEXT, event_id TEXT, payload BLOB, PRIMARY KEY(topic,event_id));`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := enqueue(ctx, tx, Message{Topic: "events", Key: "a", Payload: []byte("data")}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// 投递已成功，删除前中断。用临时触发器让 DELETE 失败，重启后触发器消失。
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, `CREATE TEMP TRIGGER interrupt BEFORE DELETE ON outbox
		BEGIN SELECT RAISE(ABORT, 'interrupted'); END`); err != nil {
		t.Fatal(err)
	}
	r := &receiver{db: db}
	if _, err := relayOnce(ctx, db, r, 1); err == nil || r.deliveries != 1 || count(ctx, db, "outbox") != 1 || count(ctx, db, "effects") != 1 {
		t.Fatalf("expected one delivery and pending retry: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	r.db = db
	if n, err := relayOnce(ctx, db, r, 1); err != nil || n != 1 {
		t.Fatalf("retry = %d, %v", n, err)
	}
	if r.deliveries != 2 || count(ctx, db, "outbox") != 0 || count(ctx, db, "effects") != 1 {
		t.Fatal("expected two deliveries, one effect and an empty outbox")
	}
}
