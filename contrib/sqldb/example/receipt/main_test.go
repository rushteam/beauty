package main

import (
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func openDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestRollbackAndReplayAfterRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "receipt.db")
	db := openDB(t, path)
	if _, err := db.ExecContext(ctx, schema); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := apply(ctx, tx, "x", "a", 100); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	check := func(scope, id string, delta, want int64, replay bool) {
		t.Helper()
		value, gotReplay, err := increment(ctx, db, scope, id, delta)
		if err != nil || value != want || gotReplay != replay {
			t.Fatalf("%s/%s: got (%d, %v, %v), want (%d, %v, nil)", scope, id, value, gotReplay, err, want, replay)
		}
	}
	check("x", "a", 5, 5, false)
	check("x", "b", 3, 8, false)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openDB(t, path)
	check("x", "a", 5, 5, true)
	if _, _, err := increment(ctx, db, "x", "a", 6); !errors.Is(err, errConflict) {
		t.Fatalf("conflicting payload: %v", err)
	}
	check("y", "a", 6, 6, false)
	check("x", "c", 1, 9, false)
}

func TestConcurrentDuplicate(t *testing.T) {
	db := openDB(t, filepath.Join(t.TempDir(), "receipt.db"))
	if _, err := db.ExecContext(t.Context(), schema); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var first atomic.Int32
	for range 8 {
		wg.Go(func() {
			value, replay, err := increment(t.Context(), db, "x", "same", 1)
			if err != nil || value != 1 {
				t.Errorf("increment = %d, %v", value, err)
			}
			if !replay {
				first.Add(1)
			}
		})
	}
	wg.Wait()
	if first.Load() != 1 {
		t.Fatalf("first executions = %d", first.Load())
	}
}
