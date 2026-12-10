package llmcheckpoint_test

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/rushteam/beauty/contrib/llm/agent/checkpoint"
	"github.com/rushteam/beauty/contrib/llmcheckpoint"
)

func TestEventStoreSequences(t *testing.T) {
	sqlite, err := llmcheckpoint.NewSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlite.Close() })
	t.Run("sqlite", func(t *testing.T) { testEventStoreSequences(t, sqlite) })

	t.Run("redis", func(t *testing.T) {
		server := miniredis.RunT(t)
		client := redis.NewClient(&redis.Options{Addr: server.Addr()})
		t.Cleanup(func() { _ = client.Close() })
		store, err := llmcheckpoint.NewRedis(client)
		if err != nil {
			t.Fatal(err)
		}
		testEventStoreSequences(t, store)
	})
}

func testEventStoreSequences(t *testing.T, log checkpoint.EventLog) {
	t.Helper()
	ctx := context.Background()
	const runID = "events-1"
	if err := log.AppendEvents(ctx, runID, checkpoint.NewEvent(checkpoint.TypeRunStarted, runID)); err != nil {
		t.Fatal(err)
	}
	const writes = 8
	positions := make([]int, writes)
	var group sync.WaitGroup
	for i := range positions {
		group.Go(func() {
			position, err := checkpoint.AppendSequenced(ctx, log, runID, checkpoint.NewEvent(checkpoint.TypeToolResult, runID))
			if err != nil {
				t.Errorf("append: %v", err)
			}
			positions[i] = position
		})
	}
	group.Wait()
	slices.Sort(positions)
	for i, pos := range positions {
		if pos != i+2 {
			t.Fatalf("concurrent positions = %v", positions)
		}
	}
	if err := log.AppendEvents(ctx, runID, checkpoint.NewEvent(checkpoint.TypeRunCompleted, runID)); err != nil {
		t.Fatal(err)
	}
	page, err := checkpoint.ReadEventPage(ctx, log, runID, 1, 2)
	if err != nil || page.Cursor != 3 || !page.HasMore || page.Tail != checkpoint.TypeRunCompleted ||
		len(page.Events) != 2 || page.Events[0].Sequence != 2 || page.Events[1].Sequence != 3 {
		t.Fatalf("page = %+v, %v", page, err)
	}
	page, err = checkpoint.ReadEventPage(ctx, log, runID, writes+2, 2)
	if err != nil || page.Cursor != writes+2 || page.HasMore || page.Tail != checkpoint.TypeRunCompleted || len(page.Events) != 0 {
		t.Fatalf("finished page = %+v, %v", page, err)
	}
}
