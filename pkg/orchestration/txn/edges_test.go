package txn_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/rushteam/beauty/pkg/orchestration/txn"
)

func TestAbortRollbackAndHookIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := txn.New()
		rolled := 0
		hook := false
		c.EnlistFunc("stage", nil, nil, func(context.Context) error { rolled++; return nil })
		func() {
			defer func() {
				if recover() != "abort" {
					t.Error("original panic lost")
				}
			}()
			_ = c.Run(t.Context(), func() error {
				c.OnCommit(func(context.Context) error { hook = true; return nil })
				panic("abort")
			})
		}()
		if err := c.Run(t.Context(), func() error { return nil }); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if rolled != 1 || hook {
			t.Errorf("rollbacks=%d leaked hook=%v", rolled, hook)
		}
	})
}

func TestCancellationRollsBackWithLiveContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := txn.New()
	failure := errors.New("rollback failed")
	rolled, committed := false, false
	c.EnlistFunc("part", nil, func(context.Context) error { committed = true; return nil }, func(ctx context.Context) error {
		if ctx.Err() != nil {
			t.Error("canceled rollback context")
		}
		rolled = true
		return failure
	})
	err := c.Run(ctx, func() error { cancel(); return nil })
	if !errors.Is(err, context.Canceled) || !errors.Is(err, failure) || !rolled || committed {
		t.Fatalf("err=%v rolled=%t committed=%t", err, rolled, committed)
	}
}

func TestRollbackContinuesAfterPanic(t *testing.T) {
	c := txn.New()
	rolled := false
	bodyErr, cleanupErr := errors.New("body"), errors.New("cleanup")
	c.EnlistFunc("first", nil, nil, func(context.Context) error { rolled = true; return nil })
	c.EnlistFunc("second", nil, nil, func(context.Context) error { panic(cleanupErr) })
	defer func() {
		if recover() != nil {
			t.Error("rollback panic escaped")
		}
	}()
	err := c.Run(t.Context(), func() error { return bodyErr })
	if !rolled || !errors.Is(err, bodyErr) || !errors.Is(err, cleanupErr) {
		t.Fatal(rolled, err)
	}
}
