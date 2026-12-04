package spire_test

import (
	"context"
	"testing"
	"time"

	"github.com/rushteam/beauty/contrib/spire"
	"github.com/rushteam/beauty/pkg/client/grpcclient"
	"github.com/rushteam/beauty/pkg/security/mtls"
	"github.com/rushteam/beauty/pkg/security/mtls/mtlstest"
	"github.com/rushteam/beauty/pkg/service/grpcserver"
	"github.com/spiffe/go-spiffe/v2/bundle/x509bundle"
	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/spiffe/go-spiffe/v2/svid/x509svid"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

func issueSVID(t *testing.T, ca *mtlstest.CA, id string) *x509svid.SVID {
	t.Helper()
	certPEM, keyPEM := ca.IssuePEM(id)
	svid, err := x509svid.Parse(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return svid
}

func bundleOf(t *testing.T, td string, ca *mtlstest.CA) *x509bundle.Bundle {
	t.Helper()
	b, err := x509bundle.Parse(spiffeid.RequireTrustDomainFromString(td), ca.PEM())
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func startServer(t *testing.T, src mtls.Source) *grpcserver.Server {
	t.Helper()
	s := grpcserver.New("127.0.0.1:0", nil, grpcserver.WithMTLS(src, nil))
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
	return s
}

func healthCheck(t *testing.T, addr string, src mtls.Source) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := grpcclient.DialContext(ctx, addr, grpcclient.WithDirect(), grpcclient.WithMTLS(src, nil))
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
	return err
}

func TestMTLSSource_WithCoreGRPC(t *testing.T) {
	caA, caB := mtlstest.NewCA(t), mtlstest.NewCA(t)
	bundles := x509bundle.NewSet(bundleOf(t, "a.example", caA), bundleOf(t, "b.example", caB))

	srvSrc := spire.NewMTLSSource(issueSVID(t, caA, "spiffe://a.example/svc/server"), bundles)
	s := startServer(t, srvSrc)
	if got := s.Metadata()[mtls.MetaIdentity]; got != "spiffe://a.example/svc/server" {
		t.Fatalf("SVID identity should be advertised, got %q", got)
	}

	cases := []struct {
		name string
		svid *x509svid.SVID
		ok   bool
	}{
		{"own trust domain", issueSVID(t, caA, "spiffe://a.example/svc/client"), true},
		{"federated trust domain", issueSVID(t, caB, "spiffe://b.example/svc/client"), true},
		{"federated CA impersonates own domain", issueSVID(t, caB, "spiffe://a.example/svc/client"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := healthCheck(t, s.Addr(), spire.NewMTLSSource(c.svid, bundles))
			if (err == nil) != c.ok {
				t.Fatalf("err=%v, want ok=%v", err, c.ok)
			}
		})
	}
}
