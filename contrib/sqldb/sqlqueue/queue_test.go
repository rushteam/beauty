package sqlqueue

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestQueueTransactionAndRecovery(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "queue.db")
	open := func() *sql.DB {
		t.Helper()
		db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	db := open()
	if _, err := db.ExecContext(ctx, Schema); err != nil {
		t.Fatal(err)
	}
	q, _ := New(db, "tasks")
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := q.Enqueue(ctx, tx, Job{ID: "rolled-back"}); err != nil || !ok {
		t.Fatalf("enqueue in transaction = %v, %v", ok, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Claim(ctx, time.Minute); !errors.Is(err, ErrEmpty) {
		t.Fatalf("rolled back job was visible: %v", err)
	}
	if ok, err := q.Enqueue(ctx, nil, Job{ID: "a", Payload: []byte{0, 255}}); err != nil || !ok {
		t.Fatalf("enqueue = %v, %v", ok, err)
	}
	if ok, err := q.Enqueue(ctx, nil, Job{ID: "a"}); err != nil || ok {
		t.Fatalf("duplicate enqueue = %v, %v", ok, err)
	}

	secondDB := open()
	second, _ := New(secondDB, "tasks")
	var wg sync.WaitGroup
	type result struct {
		lease Lease
		err   error
	}
	results := make(chan result, 2)
	for _, consumer := range []*Queue{q, second} {
		wg.Go(func() {
			lease, err := consumer.Claim(ctx, time.Minute)
			results <- result{lease, err}
		})
	}
	wg.Wait()
	close(results)
	var old Lease
	claims := 0
	for r := range results {
		switch {
		case r.err == nil:
			claims++
			old = r.lease
		case !errors.Is(r.err, ErrEmpty):
			t.Fatal(r.err)
		}
	}
	if claims != 1 || old.ID != "a" || old.Attempt != 1 || string(old.Payload) != "\x00\xff" {
		t.Fatalf("claims = %d, lease = %+v", claims, old)
	}
	if expiry, err := second.Renew(ctx, old, 2*time.Minute); err != nil || !expiry.After(old.ExpiresAt) {
		t.Fatalf("renew = %v, %v", expiry, err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE beauty_sqlqueue_jobs SET available_at = 0"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	recovered, err := second.Claim(ctx, time.Minute)
	if err != nil || recovered.Attempt != 2 || recovered.Token == old.Token {
		t.Fatalf("recovered = %+v, %v", recovered, err)
	}
	if err := second.Ack(ctx, old); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale acknowledgement = %v", err)
	}
	if err := second.Retry(ctx, recovered, time.Time{}); err != nil {
		t.Fatal(err)
	}
	final, err := second.Claim(ctx, time.Minute)
	if err != nil || final.Attempt != 3 {
		t.Fatalf("retry = %+v, %v", final, err)
	}
	if err := second.Ack(ctx, final); err != nil {
		t.Fatal(err)
	}
	if _, err := second.Claim(ctx, time.Minute); !errors.Is(err, ErrEmpty) {
		t.Fatalf("acked job was visible: %v", err)
	}
}
