package beauty

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rushteam/beauty/pkg/service/discover"
)

type serviceFunc func(context.Context) error

func (s serviceFunc) Start(ctx context.Context) error { return s(ctx) }
func (serviceFunc) String() string                    { return "test" }

func TestCanceledStartSkipsServices(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	called := false
	after := false
	app := New(WithService(serviceFunc(func(context.Context) error { called = true; return nil })))
	app.Hook(EventAfterRun, func(*App) { after = true })
	if err := app.Start(ctx); err != nil || called || !after || app.Ready() {
		t.Fatalf("err=%v called=%v cleanup=%v", err, called, after)
	}
}

type slowRollback struct {
	*orderingService
	peerDone chan struct{}
	blocked  bool
}

func (s *slowRollback) Start(ctx context.Context) error {
	<-ctx.Done()
	select {
	case <-s.peerDone:
	case <-time.After(300 * time.Millisecond):
		s.blocked = true
	}
	return nil
}

func TestRegistrationFailureStopsPeersBeforeCleanup(t *testing.T) {
	svc := &slowRollback{orderingService: &orderingService{name: "a"}, peerDone: make(chan struct{})}
	peer := serviceFunc(func(ctx context.Context) error { <-ctx.Done(); close(svc.peerDone); return nil })
	want := errors.New("registration failed")
	app := New(WithService(svc), WithService(peer), WithRegistry(failingRegistry{want}), WithServiceErrorPropagation(true))
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := app.Start(ctx); err != want || svc.blocked {
		t.Fatalf("err=%v waited for peer=%v", err, svc.blocked)
	}
}

type registryFunc func(context.Context, discover.Service) (context.CancelFunc, error)

func (r registryFunc) Register(ctx context.Context, s discover.Service) (context.CancelFunc, error) {
	return r(ctx, s)
}

func TestShutdownDuringRegistration(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var second, rolledBack bool
	first := registryFunc(func(context.Context, discover.Service) (context.CancelFunc, error) {
		cancel()
		return func() { rolledBack = true }, nil
	})
	late := registryFunc(func(context.Context, discover.Service) (context.CancelFunc, error) {
		second = true
		return func() {}, nil
	})
	svc := &orderingService{name: "svc"}
	app := New(WithService(svc), WithRegistry(first), WithRegistry(late))
	if err := app.Start(ctx); err != nil || second || !rolledBack {
		t.Fatalf("err=%v late registration=%v rollback=%v", err, second, rolledBack)
	}
}

func TestPartialRegistrationDrains(t *testing.T) {
	reg := &orderingRegistry{}
	svc := &orderingService{name: "svc"}
	const delay = 20 * time.Millisecond
	app := New(WithService(svc), WithRegistry(reg), WithRegistry(failingRegistry{errors.New("fail")}), WithShutdownDrainDelay(delay))
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if delta := time.Duration(svc.stoppedAt.Load() - reg.deregAt.Load()); reg.deregAt.Load() == 0 || delta < delay {
		t.Fatalf("drained for %s", delta)
	}
}

func TestShutdownJoinedError(t *testing.T) {
	want := errors.New("flush failed")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	app := New(WithServiceErrorPropagation(true), WithService(serviceFunc(func(ctx context.Context) error {
		cancel()
		<-ctx.Done()
		return errors.Join(ctx.Err(), want)
	})))
	if err := app.Start(ctx); !errors.Is(err, want) {
		t.Fatalf("error lost: %v", err)
	}
}

type emptyComponent struct{}

func (emptyComponent) Name() string             { return "noop" }
func (emptyComponent) Init() context.CancelFunc { return nil }

func TestOptionalCleanup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reg := registryFunc(func(context.Context, discover.Service) (context.CancelFunc, error) { cancel(); return nil, nil })
	app := New(WithComponent(emptyComponent{}), WithService(&orderingService{name: "test"}), WithRegistry(reg))
	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestCancelAfterReadyStillRunsServiceCleanup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stopped := false
	app := New(WithService(serviceFunc(func(ctx context.Context) error { <-ctx.Done(); stopped = true; return nil })))
	app.Hook(EventBeforeRun, func(a *App) {
		if !a.Ready() {
			t.Error("expected application readiness before service start")
		}
		cancel()
	})
	app.Hook(EventAfterRun, func(*App) {
		if !stopped {
			t.Error("service cleanup skipped")
		}
	})
	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}
}
