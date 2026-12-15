package changefeed_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/rushteam/beauty/contrib/sqldb/changefeed"
	_ "modernc.org/sqlite"
)

func TestFeedTransactionsAndRetention(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, changefeed.Schema); err != nil {
		t.Fatal(err)
	}
	f := changefeed.New(db)
	appendChanges := func(stream string, commit bool, changes ...changefeed.Change) {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		for _, change := range changes {
			if _, err := f.Append(ctx, tx, stream, change); err != nil {
				t.Fatal(err)
			}
		}
		if commit {
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
	}

	appendChanges("a", false, changefeed.Change{Key: "rolled-back"})
	appendChanges("a", true, changefeed.Change{Key: "1", Payload: []byte("opaque")}, changefeed.Change{Key: "1", Deleted: true})
	appendChanges("b", true, changefeed.Change{Key: "other"})
	first, err := f.Read(ctx, "a", 0, 1)
	if err != nil || first.Next != 1 || first.Head != 2 || len(first.Records) != 1 || string(first.Records[0].Payload) != "opaque" {
		t.Fatalf("first page = %+v, %v", first, err)
	}
	second, err := f.Read(ctx, "a", first.Next, 2)
	if err != nil || second.Next != 2 || len(second.Records) != 1 || !second.Records[0].Deleted {
		t.Fatalf("second page = %+v, %v", second, err)
	}
	if err := f.Prune(ctx, "a", 100); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Read(ctx, "a", 1, 1); !errors.Is(err, changefeed.ErrCursorExpired) {
		t.Fatalf("expired cursor = %v", err)
	}
	if head, err := f.Head(ctx, nil, "a"); err != nil || head != 2 {
		t.Fatalf("head = %d, %v", head, err)
	}
	appendChanges("a", true, changefeed.Change{Key: "2"})
	next, err := f.Read(ctx, "a", 2, 2)
	if err != nil || next.Next != 3 || len(next.Records) != 1 || next.Records[0].Key != "2" {
		t.Fatalf("page after prune = %+v, %v", next, err)
	}
	isolated, err := f.Read(ctx, "b", 0, 2)
	if err != nil || isolated.Head != 1 || len(isolated.Records) != 1 || isolated.Records[0].Key != "other" {
		t.Fatalf("other stream = %+v, %v", isolated, err)
	}
}
