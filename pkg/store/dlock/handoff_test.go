package dlock_test

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/rushteam/beauty/pkg/store/dlock"
)

func TestCancelRacingHandoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := dlock.NewMemory()
		for range 32 {
			first, ok, err := m.TryLock(t.Context(), "key")
			if err != nil || !ok {
				t.Fatal("previous lock stranded", err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { _, err := m.Lock(ctx, "key"); done <- err }()
			synctest.Wait()
			cancel()
			if err := first.Unlock(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != context.Canceled {
				t.Fatal(err)
			}
		}
	})
}
