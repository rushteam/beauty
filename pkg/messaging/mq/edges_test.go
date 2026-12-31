package mq_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/rushteam/beauty/pkg/messaging/mq"
)

func TestBackpressureUnblocksOnShutdown(t *testing.T) {
	for _, mode := range []string{"unsubscribe", "close"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				bus := mq.NewInProc(mq.WithDefaultBuffer(1))
				defer bus.Close()
				sub, unsubscribe := context.WithCancel(t.Context())
				defer unsubscribe()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				hold := make(chan struct{})
				defer close(hold)
				if err := bus.Subscribe(sub, "t", func(context.Context, mq.Message) error { <-hold; return nil }); err != nil {
					t.Fatal(err)
				}
				for range 2 {
					if err := bus.Publish(ctx, msg("t", "x")); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
				}
				done := make(chan error, 1)
				go func() { done <- bus.Publish(ctx, msg("t", "queued")) }()
				synctest.Wait()
				if mode == "close" {
					_ = bus.Close()
				} else {
					unsubscribe()
				}
				synctest.Wait()
				select {
				case err := <-done:
					if mode == "close" && !errors.Is(err, mq.ErrClosed) {
						t.Error(err)
					}
				default:
					t.Fatal("publisher stuck after shutdown")
				}
			})
		})
	}
}

type partial struct{ first context.Context }

func (p *partial) Subscribe(ctx context.Context, topic string, h mq.Handler, opts ...mq.SubscribeOption) error {
	if p.first == nil {
		p.first = ctx
		return nil
	}
	return errors.New("failed")
}
func TestPartialSubscribeRollback(t *testing.T) {
	sub := &partial{}
	c := mq.NewConsumer(sub).Handle("a", nil).Handle("b", nil)
	if err := c.Start(t.Context()); err == nil || sub.first.Err() == nil {
		t.Fatal("first subscription still active")
	}
}

func TestPublisherAndSubscribersOwnPayloads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bus := mq.NewInProc()
		defer bus.Close()
		original := msg("t", "hello")
		original.Headers = map[string]string{"x": "old"}
		gate := make(chan struct{})
		got := make(chan mq.Message, 1)
		if err := bus.Subscribe(t.Context(), "t", func(_ context.Context, m mq.Message) error { <-gate; got <- m; return nil }); err != nil {
			t.Fatal(err)
		}
		if err := bus.Publish(t.Context(), original); err != nil {
			t.Fatal(err)
		}
		original.Body[0] = 'X'
		original.Headers["x"] = "new"
		close(gate)
		m := <-got
		if string(m.Body) != "hello" || m.Headers["x"] != "old" {
			t.Error(string(m.Body), m.Headers)
		}
	})
}
