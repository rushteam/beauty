package nacos

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nacos-group/nacos-sdk-go/v2/clients/naming_client"
	"github.com/nacos-group/nacos-sdk-go/v2/model"
	"github.com/nacos-group/nacos-sdk-go/v2/vo"
	"github.com/rushteam/beauty"
	"github.com/rushteam/beauty/pkg/infra/nacos"
	"github.com/rushteam/beauty/pkg/service/discover"
)

type rejectedRegistrationClient struct{ fakeNaming }

func (*rejectedRegistrationClient) RegisterInstance(vo.RegisterInstanceParam) (bool, error) {
	return false, nil
}

type testRegistrationService struct{}

func (testRegistrationService) ID() string                  { return "svc-1" }
func (testRegistrationService) Name() string                { return "svc" }
func (testRegistrationService) Kind() string                { return "grpc" }
func (testRegistrationService) Addr() string                { return "127.0.0.1:8080" }
func (testRegistrationService) Metadata() map[string]string { return nil }

func TestRegister_TreatsFalseResultAsFailure(t *testing.T) {
	client := &rejectedRegistrationClient{}
	original := newNamingClient
	newNamingClient = func(*nacos.Config) (naming_client.INamingClient, error) { return client, nil }
	t.Cleanup(func() { newNamingClient = original })

	reg := NewRegistry(&Config{})
	stop, err := reg.Register(context.Background(), testRegistrationService{})
	if err == nil || !strings.Contains(err.Error(), "SDK returned false") {
		t.Fatalf("Register error = %v, want an error reporting the SDK rejection", err)
	}
	if got := client.closed.Load(); got != 1 {
		t.Fatalf("CloseClient called %d times, want 1", got)
	}
	stop()
}

type backgroundNamingClient struct {
	fakeNaming
	register   func() (bool, error)
	deregister func()
}

func (c *backgroundNamingClient) RegisterInstance(vo.RegisterInstanceParam) (bool, error) {
	return c.register()
}

func (c *backgroundNamingClient) DeregisterInstance(vo.DeregisterInstanceParam) (bool, error) {
	c.deregister()
	return true, nil
}

type registrationAppService struct {
	testRegistrationService
	started chan struct{}
	onStop  func()
}

func (s *registrationAppService) String() string { return s.Name() }

func (s *registrationAppService) Start(ctx context.Context) error {
	close(s.started)
	<-ctx.Done()
	s.onStop()
	return nil
}

func TestApp_NacosRegistersAfterRecovery(t *testing.T) {
	var attempts atomic.Int32
	var available atomic.Bool
	var deregistered atomic.Bool
	firstFailure, registered := make(chan struct{}), make(chan struct{})
	client := &backgroundNamingClient{
		register:   func() (bool, error) { close(registered); return true, nil },
		deregister: func() { deregistered.Store(true) },
	}
	original := newNamingClient
	newNamingClient = func(*nacos.Config) (naming_client.INamingClient, error) {
		attempt := attempts.Add(1)
		if available.Load() {
			return client, nil
		}
		return &backgroundNamingClient{register: func() (bool, error) {
			if attempt == 1 {
				close(firstFailure)
			}
			return false, fmt.Errorf("nacos unavailable")
		}}, nil
	}
	t.Cleanup(func() { newNamingClient = original })

	stoppedAfterDeregister := make(chan bool, 1)
	service := &registrationAppService{
		started: make(chan struct{}),
		onStop:  func() { stoppedAfterDeregister <- deregistered.Load() },
	}
	reg := NewRegistry(&Config{RegisterRetryInitial: 10 * time.Millisecond, RegisterRetryMax: 20 * time.Millisecond})
	app := beauty.New(beauty.WithService(service), beauty.WithRegistry(reg))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = app.Start(ctx) }()
	t.Cleanup(func() { cancel(); <-done })

	select {
	case <-firstFailure:
	case <-time.After(time.Second):
		t.Fatal("first registration was not attempted")
	}
	select {
	case <-service.started:
	case <-time.After(time.Second):
		t.Fatal("service did not start during Nacos outage")
	}
	select {
	case <-stoppedAfterDeregister:
		t.Fatal("service stopped after failed registration")
	default:
	}
	available.Store(true)
	select {
	case <-registered:
	case <-time.After(time.Second):
		t.Fatal("service did not register after Nacos recovered")
	}
	cancel()
	select {
	case ordered := <-stoppedAfterDeregister:
		if !ordered || attempts.Load() < 2 || client.closed.Load() != 1 {
			t.Fatal("service must retry, then deregister and close the client before stopping")
		}
	case <-time.After(time.Second):
		t.Fatal("service did not stop after shutdown")
	}
}

func TestRegisterInBackground_CleansUpSuccessDuringShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started, unblock := make(chan struct{}), make(chan struct{})
		var deregistered atomic.Int32
		client := &backgroundNamingClient{
			register:   func() (bool, error) { close(started); <-unblock; return true, nil },
			deregister: func() { deregistered.Add(1) },
		}
		original := newNamingClient
		newNamingClient = func(*nacos.Config) (naming_client.INamingClient, error) { return client, nil }
		t.Cleanup(func() { newNamingClient = original })
		reg := NewRegistry(&Config{})
		stop, err := reg.RegisterInBackground(context.Background(), testRegistrationService{})
		if err != nil {
			t.Fatal(err)
		}
		<-started
		done := make(chan struct{})
		go func() { defer close(done); stop() }()
		synctest.Wait()
		select {
		case <-done:
			t.Error("shutdown completed before the registration request returned")
		default:
		}
		close(unblock)
		<-done
		stop()
		if deregistered.Load() != 1 || client.closed.Load() != 1 {
			t.Fatal("late registration must be deregistered and its client closed exactly once")
		}
	})
}

func TestFilterInstances_BeautyFormat(t *testing.T) {
	reg := &Registry{
		c:     &Config{},
		codec: discover.NewBeautyCodec(),
	}
	instances := []model.Instance{
		{InstanceId: "2", ServiceName: "svc", Ip: "127.0.0.1", Port: 8080, Enable: true, Healthy: true, Weight: 1, Metadata: map[string]string{"kind": "grpc"}},
		{InstanceId: "1", ServiceName: "svc", Ip: "127.0.0.1", Port: 8081, Enable: true, Healthy: true, Weight: 1, Metadata: map[string]string{"kind": "grpc"}},
		{InstanceId: "3", ServiceName: "svc", Ip: "127.0.0.1", Port: 8082, Enable: true, Healthy: false, Weight: 1, Metadata: map[string]string{"kind": "grpc"}},
		{InstanceId: "4", ServiceName: "svc", Ip: "127.0.0.1", Port: 8083, Enable: true, Healthy: true, Weight: 0, Metadata: map[string]string{"kind": "grpc"}},
		{InstanceId: "5", ServiceName: "svc", Ip: "127.0.0.1", Port: 8084, Enable: true, Healthy: true, Weight: 1, Metadata: map[string]string{"kind": "http"}},
	}

	got := reg.filterInstances(instances)
	want := []discover.ServiceInfo{
		{ID: "1", Name: "svc", Addr: fmt.Sprintf("%s:%d", "127.0.0.1", 8081), Metadata: map[string]string{"kind": "grpc"}},
		{ID: "2", Name: "svc", Addr: fmt.Sprintf("%s:%d", "127.0.0.1", 8080), Metadata: map[string]string{"kind": "grpc"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("want %v, got %v", want, got)
	}
}
