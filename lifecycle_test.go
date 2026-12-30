package beauty

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/rushteam/beauty/pkg/service/discover"
	"github.com/rushteam/beauty/pkg/service/grpcserver"
	"github.com/rushteam/beauty/pkg/service/tcpserver"
	"github.com/rushteam/beauty/pkg/service/webserver"
)

func TestListenFailureDoesNotRegister(t *testing.T) {
	for name, srv := range map[string]Service{
		"http": webserver.New("invalid-address", http.NotFoundHandler()),
		"grpc": grpcserver.New("invalid-address", nil),
		"tcp":  tcpserver.New("invalid-address", nil),
	} {
		t.Run(name, func(t *testing.T) {
			reg := &stubRegistry{}
			peer := &stubService{name: "peer"}
			app := New(WithService(srv), WithService(peer), WithRegistry(reg), WithServiceErrorPropagation(true))
			after := false
			app.Hook(EventAfterRun, func(*App) { after = peer.stopped.Load() != 0 })
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			err := app.Start(ctx)
			var addrErr *net.AddrError
			if !errors.As(err, &addrErr) || !after {
				t.Fatalf("Start = %v, peer stopped before hook = %v", err, after)
			}
			select {
			case <-srv.(ReadyNotifier).Ready():
				t.Fatal("listen failure signaled ready")
			default:
			}
			if reg.registered2.Load() || app.ServicesReady() || app.Ready() {
				t.Fatal("failed listener was registered or app stayed ready")
			}
		})
	}
}

type gatedService struct {
	*orderingService
	ready chan struct{}
}

func (s *gatedService) Ready() <-chan struct{} { return s.ready }
func (s *gatedService) Start(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestServicesReady(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	svc := &gatedService{orderingService: &orderingService{name: "gated"}, ready: make(chan struct{})}
	reg := &stubRegistry{}
	app := New(WithService(svc), WithService(&stubService{}), WithRegistry(reg), WithServiceErrorPropagation(true))
	done := make(chan error, 1)
	go func() { done <- app.Start(ctx) }()
	waitReady(t, app)
	if app.ServicesReady() {
		t.Fatal("ready before listener")
	}
	close(svc.ready)
	waitServicesReady(t, app)
	if !reg.registered2.Load() {
		t.Fatal("expected all services ready and registered")
	}
	cancel()
	if err := <-done; err != nil || app.ServicesReady() {
		t.Fatalf("normal shutdown: err=%v ready=%v", err, app.ServicesReady())
	}
}

type failingRegistry struct{ err error }

func (r failingRegistry) Register(context.Context, discover.Service) (context.CancelFunc, error) {
	return nil, r.err
}

func TestRegistrationFailure(t *testing.T) {
	want := errors.New("registration failed")
	reg := &orderingRegistry{}
	app := New(WithService(&orderingService{name: "svc"}), WithRegistry(reg),
		WithRegistry(failingRegistry{want}), WithServiceErrorPropagation(true))
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if got := app.Start(ctx); got != want || reg.deregAt.Load() == 0 {
		t.Fatalf("Start = %v, rollback at %d", got, reg.deregAt.Load())
	}
}

func waitServicesReady(t *testing.T, app *App) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for !app.ServicesReady() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !app.ServicesReady() {
		t.Fatal("services did not become ready")
	}
}
