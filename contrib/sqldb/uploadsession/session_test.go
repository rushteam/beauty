package uploadsession_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/rushteam/beauty/contrib/sqldb/changefeed"
	"github.com/rushteam/beauty/contrib/sqldb/sqlqueue"
	"github.com/rushteam/beauty/contrib/sqldb/uploadsession"
	_ "modernc.org/sqlite"
)

func TestConfirmAndCleanup(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, schema := range []string{uploadsession.Schema, sqlqueue.Schema, changefeed.Schema} {
		if _, err := db.ExecContext(ctx, schema); err != nil {
			t.Fatal(err)
		}
	}
	sessions, _ := uploadsession.New(db, "uploads")
	queue, _ := sqlqueue.New(db, "confirmed")
	feed := changefeed.New(db)
	newSession := func(id string) uploadsession.Session {
		return uploadsession.Session{ID: id, Key: "objects/" + id, ExpiresAt: time.Now().Add(time.Hour), Data: []byte(id)}
	}
	for _, id := range []string{"a", "b"} {
		if err := sessions.Create(ctx, newSession(id)); err != nil {
			t.Fatal(err)
		}
	}
	duplicate := newSession("other")
	duplicate.Key = newSession("a").Key
	if err := sessions.Create(ctx, duplicate); !errors.Is(err, uploadsession.ErrExists) {
		t.Fatalf("duplicate key = %v", err)
	}
	wantErr := errors.New("temporary error")
	checks := 0
	verify := func(_ context.Context, session uploadsession.Session) error {
		checks++
		if session.Key != "objects/a" {
			t.Fatalf("verify key = %s", session.Key)
		}
		return nil
	}
	publish := func(ctx context.Context, tx *sql.Tx, session uploadsession.Session) error {
		if _, err := queue.Enqueue(ctx, tx, sqlqueue.Job{ID: session.ID, Payload: session.Data}); err != nil {
			return err
		}
		_, err := feed.Append(ctx, tx, "uploads", changefeed.Change{Key: session.Key})
		return err
	}
	if _, err := sessions.Confirm(ctx, "a", verify, func(ctx context.Context, tx *sql.Tx, session uploadsession.Session) error {
		if err := publish(ctx, tx, session); err != nil {
			return err
		}
		return wantErr
	}); !errors.Is(err, wantErr) {
		t.Fatalf("publish error = %v", err)
	}
	if _, err := queue.Claim(ctx, time.Minute); !errors.Is(err, sqlqueue.ErrEmpty) {
		t.Fatalf("job survived rollback: %v", err)
	}
	if head, err := feed.Head(ctx, nil, "uploads"); err != nil || head != 0 {
		t.Fatalf("feed survived rollback: %d, %v", head, err)
	}
	for range 2 {
		session, err := sessions.Confirm(ctx, "a", verify, publish)
		if err != nil || session.Status != uploadsession.Confirmed {
			t.Fatalf("confirm = %+v, %v", session, err)
		}
	}
	if checks != 2 {
		t.Fatalf("verify ran %d times, want 2", checks)
	}
	if head, err := feed.Head(ctx, nil, "uploads"); err != nil || head != 1 {
		t.Fatalf("feed head = %d, %v", head, err)
	}
	if lease, err := queue.Claim(ctx, time.Minute); err != nil || string(lease.Payload) != "a" {
		t.Fatalf("job = %+v, %v", lease, err)
	}

	cutoff := time.Now()
	if _, err := db.ExecContext(ctx, "UPDATE beauty_upload_sessions SET expires_at = 0"); err != nil {
		t.Fatal(err)
	}
	ids, err := sessions.ExpiredIDs(ctx, cutoff, "", 1)
	if err != nil || len(ids) != 1 || ids[0] != "b" {
		t.Fatalf("expired = %v, %v", ids, err)
	}
	if _, err := sessions.Confirm(ctx, "b", verify, nil); !errors.Is(err, uploadsession.ErrExpired) {
		t.Fatalf("confirm expired session = %v", err)
	}
	if done, err := sessions.Cleanup(ctx, "b", cutoff, func(context.Context, uploadsession.Session) error { return wantErr }); done || !errors.Is(err, wantErr) {
		t.Fatalf("cleanup error = %v, %v", done, err)
	}
	calls := 0
	remove := func(_ context.Context, session uploadsession.Session) error {
		calls++
		if session.ID != "b" {
			t.Fatalf("remove session = %+v", session)
		}
		return nil
	}
	if done, err := sessions.Cleanup(ctx, "b", cutoff, remove); err != nil || !done {
		t.Fatalf("cleanup expired session = %v, %v", done, err)
	}
	for _, id := range []string{"a", "b"} {
		if done, err := sessions.Cleanup(ctx, id, cutoff, remove); err != nil || done {
			t.Fatalf("cleanup terminal session = %v, %v", done, err)
		}
	}
	if calls != 1 {
		t.Fatalf("remove calls = %d", calls)
	}
}
