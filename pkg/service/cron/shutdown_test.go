package cron

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

type testElection struct{ lose chan struct{} }

func (e testElection) Run(ctx context.Context, _ string, elected func(context.Context)) error {
	leader, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-e.lose:
			cancel()
		case <-ctx.Done():
		}
	}()
	elected(leader)
	<-ctx.Done()
	return ctx.Err()
}

func TestLeadershipLossCancelsActiveJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		e := testElection{make(chan struct{})}
		started, exited := make(chan struct{}), make(chan struct{})
		c := New(WithLeaderElector(e, "test"), WithCronHandler("@every 1s", func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			close(exited)
			return nil
		}))
		go func() { _ = c.Start(ctx) }()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("job not started")
		}
		close(e.lose)
		synctest.Wait()
		select {
		case <-exited:
		default:
			t.Error("job kept running after leadership loss")
		}
	})
}

func TestStopWaitsForJobCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		c := New(WithCronHandler("@every 1s", func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			<-release
			return nil
		}))
		go func() { defer close(done); _ = c.Start(ctx) }()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("job not started")
		}
		cancel()
		synctest.Wait()
		select {
		case <-done:
			t.Error("Start returned before cleanup")
		default:
		}
		close(release)
		<-done
	})
}

func TestJobCleanupTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		started, release := make(chan struct{}), make(chan struct{})
		defer close(release)
		done := make(chan error, 1)
		c := New(WithShutdownTimeout(time.Second), WithCronHandler("@every 1s", func(context.Context) error {
			close(started)
			<-release
			return nil
		}))
		go func() { done <- c.Start(ctx) }()
		<-started
		cancel()
		select {
		case err := <-done:
			if err != context.DeadlineExceeded {
				t.Error(err)
			}
		case <-time.After(2 * time.Second):
			t.Error("ignored shutdown deadline")
		}
	})
}
