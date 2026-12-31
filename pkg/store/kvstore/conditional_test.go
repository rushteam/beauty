package kvstore_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rushteam/beauty/pkg/store/kvstore"
)

func TestConditionalMemory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := kvstore.NewMemory()
		defer m.Stop()
		ctx := t.Context()
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if ok, err := m.SetNX(canceled, "k", nil, 0); ok || err != context.Canceled {
			t.Errorf("canceled claim %v %v", ok, err)
		}
		if _, err := m.Incr(ctx, "counter", 4, time.Second); err != nil {
			t.Fatal(err)
		}
		if b, ok, err := m.Get(ctx, "counter"); !ok || err != nil || string(b) != "4" {
			t.Errorf("counter %s %v %v", b, ok, err)
		}
		value := []byte("5")
		if ok, err := m.CompareAndSwap(ctx, "counter", []byte("4"), value, 2*time.Second); !ok || err != nil {
			t.Fatal(ok, err)
		}
		value[0] = '9'
		time.Sleep(time.Second)
		if n, ok, err := m.GetInt(ctx, "counter"); !ok || err != nil || n != 5 {
			t.Errorf("after swap %d %v %v", n, ok, err)
		}
		if ok, err := m.CompareAndDelete(canceled, "counter", []byte("5")); ok || err != context.Canceled {
			t.Fatal(ok, err)
		}
		if n, err := m.Incr(ctx, "counter", 1, time.Minute); err != nil || n != 6 {
			t.Errorf("increment %d %v", n, err)
		}
		time.Sleep(time.Second)
		if ok, err := m.CompareAndSwap(ctx, "counter", []byte("6"), nil, 0); ok || err != nil {
			t.Fatal(ok, err)
		}
		if ok, err := m.CompareAndDelete(ctx, "counter", []byte("6")); ok || err != nil {
			t.Fatal(ok, err)
		}
	})
}
