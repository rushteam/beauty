package grpcclient

import (
	"context"
	"crypto/x509"
	"errors"
	"maps"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rushteam/beauty/pkg/security/mtls"
	"github.com/rushteam/beauty/pkg/security/mtls/mtlstest"
	"github.com/rushteam/beauty/pkg/service/discover"
	"github.com/rushteam/beauty/pkg/service/grpcserver"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

const (
	testTD    = "prod.example.com"
	userSvcID = "spiffe://prod.example.com/svc/user"
	orderID   = "spiffe://prod.example.com/svc/order"
)

// startMTLSServer 启动一个启用 mTLS 的 grpcserver，返回其注册信息（地址 + metadata）。
func startMTLSServer(t *testing.T, src mtls.Source, opts ...grpcserver.Option) discover.ServiceInfo {
	t.Helper()
	opts = append([]grpcserver.Option{grpcserver.WithMTLS(src, mtls.AuthorizeMemberOf(testTD))}, opts...)
	s := grpcserver.New("127.0.0.1:0", nil, opts...)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.Start(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	<-s.Ready()
	return discover.ServiceInfo{Name: "health", Addr: s.Addr(), Metadata: maps.Clone(s.Metadata())}
}

func checkHealth(t *testing.T, disc discover.Discovery, src mtls.Source, authz mtls.Authorizer) error {
	t.Helper()
	conn, err := Dial("beauty://health", WithRegistry(disc), WithMTLS(src, authz))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
	return err
}

func TestMTLS_DiscoveryIdentityMatches(t *testing.T) {
	ca := mtlstest.NewCA(t)
	info := startMTLSServer(t, ca.Source(userSvcID))

	if info.Metadata[mtls.MetaMode] != mtls.ModeMTLS || info.Metadata[mtls.MetaIdentity] != userSvcID {
		t.Fatalf("server should advertise mTLS identity, metadata=%v", info.Metadata)
	}

	disc := &fakeDiscovery{services: []discover.ServiceInfo{info}}
	if err := checkHealth(t, disc, ca.Source(orderID), mtls.AuthorizeMemberOf(testTD)); err != nil {
		t.Fatalf("mTLS call failed: %v", err)
	}
}

func TestMTLS_RegistryTamperedIdentity(t *testing.T) {
	ca := mtlstest.NewCA(t)
	info := startMTLSServer(t, ca.Source(userSvcID))

	for name, advertised := range map[string]string{
		"other identity": orderID,
		"malformed":      "not-a-spiffe-id",
	} {
		t.Run(name, func(t *testing.T) {
			tampered := info
			tampered.Metadata = maps.Clone(info.Metadata)
			tampered.Metadata[mtls.MetaIdentity] = advertised
			disc := &fakeDiscovery{services: []discover.ServiceInfo{tampered}}

			err := checkHealth(t, disc, ca.Source(orderID), mtls.AuthorizeMemberOf(testTD))
			if status.Code(err) != codes.Unavailable {
				t.Fatalf("want Unavailable when identity mismatches, got %v", err)
			}
		})
	}
}

func TestMTLS_RegistryCannotWidenLocalPolicy(t *testing.T) {
	ca := mtlstest.NewCA(t)
	info := startMTLSServer(t, ca.Source(userSvcID))
	disc := &fakeDiscovery{services: []discover.ServiceInfo{info}}

	// 注册中心声明的身份与证书一致，但本地策略只接受 order，仍应拒绝。
	err := checkHealth(t, disc, ca.Source(orderID), mtls.AuthorizeID(mtls.MustParseID(orderID)))
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("local authorizer must still apply, got %v", err)
	}
}

func TestMTLS_NoAdvertisedIdentity(t *testing.T) {
	ca := mtlstest.NewCA(t)
	info := startMTLSServer(t, ca.Source(userSvcID))
	delete(info.Metadata, mtls.MetaIdentity)
	disc := &fakeDiscovery{services: []discover.ServiceInfo{info}}

	if err := checkHealth(t, disc, ca.Source(orderID), mtls.AuthorizeMemberOf(testTD)); err != nil {
		t.Fatalf("without advertised identity only local policy applies, got %v", err)
	}
}

func TestMTLS_ClientFromUntrustedCA(t *testing.T) {
	ca, other := mtlstest.NewCA(t), mtlstest.NewCA(t)
	info := startMTLSServer(t, ca.Source(userSvcID))
	disc := &fakeDiscovery{services: []discover.ServiceInfo{info}}

	cliSrc := mtls.StaticSource(other.Issue(orderID), ca.Pool())
	if err := checkHealth(t, disc, cliSrc, nil); err == nil {
		t.Fatal("server should reject client certificate from an untrusted CA")
	}
}

func TestMTLS_PeerAuthorizer(t *testing.T) {
	ca := mtlstest.NewCA(t)
	var gotPeer atomic.Value // string
	info := startMTLSServer(t, ca.Source(userSvcID),
		grpcserver.WithPeerAuthorizer(func(ctx context.Context, fullMethod string, _ *x509.Certificate) error {
			id, _ := grpcserver.PeerID(ctx)
			gotPeer.Store(id.String())
			if fullMethod == healthpb.Health_Check_FullMethodName && id.String() != orderID {
				return errors.New("only order may check health")
			}
			return nil
		}))
	disc := &fakeDiscovery{services: []discover.ServiceInfo{info}}

	if err := checkHealth(t, disc, ca.Source(orderID), nil); err != nil {
		t.Fatalf("order should be allowed: %v", err)
	}
	if got, _ := gotPeer.Load().(string); got != orderID {
		t.Fatalf("PeerID = %q, want %q", got, orderID)
	}

	err := checkHealth(t, disc, ca.Source("spiffe://prod.example.com/svc/report"), nil)
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("want PermissionDenied, got %v", err)
	}
	if msg := status.Convert(err).Message(); msg != "permission denied" {
		t.Fatalf("denial reason should not leak to client, got %q", msg)
	}
}

func TestMTLS_Direct(t *testing.T) {
	ca := mtlstest.NewCA(t)
	info := startMTLSServer(t, ca.Source(userSvcID))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := DialContext(ctx, info.Addr, WithDirect(),
		WithMTLS(ca.Source(orderID), mtls.AuthorizeID(mtls.MustParseID(userSvcID))))
	if err != nil {
		t.Fatalf("direct mTLS dial failed: %v", err)
	}
	defer conn.Close()
	if _, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{}); err != nil {
		t.Fatalf("direct mTLS call failed: %v", err)
	}
}

func TestBuildState_IdentityAttribute(t *testing.T) {
	state := buildState([]discover.ServiceInfo{
		{Addr: "10.0.0.1:8080", Metadata: map[string]string{mtls.MetaIdentity: userSvcID}},
		{Addr: "10.0.0.2:8080", Metadata: map[string]string{"env": "prod"}},
	})
	if got, _ := state.Addresses[0].Attributes.Value(identityAttrKey{}).(string); got != userSvcID {
		t.Fatalf("identity attribute = %q", got)
	}
	if state.Addresses[1].Attributes != nil {
		t.Fatal("address without identity should have nil Attributes")
	}
}
