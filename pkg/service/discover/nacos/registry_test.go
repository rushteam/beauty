package nacos

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/nacos-group/nacos-sdk-go/v2/clients/naming_client"
	"github.com/nacos-group/nacos-sdk-go/v2/model"
	"github.com/nacos-group/nacos-sdk-go/v2/vo"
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
