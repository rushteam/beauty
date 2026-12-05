package webserver

import (
	"crypto/tls"
	"net/http"
	"testing"

	"github.com/rushteam/beauty/pkg/security/mtls"
	"github.com/rushteam/beauty/pkg/security/mtls/mtlstest"
)

func TestWithTLS_AdvertisesSchemeAndMode(t *testing.T) {
	mux := http.NewServeMux()

	plain := New("127.0.0.1:0", mux, WithTLSConfig(nil)).Metadata()
	if _, ok := plain["scheme"]; ok {
		t.Fatalf("nil TLS config must stay plaintext, metadata=%v", plain)
	}
	if _, ok := plain[mtls.MetaMode]; ok {
		t.Fatalf("nil TLS config must not advertise a TLS mode, metadata=%v", plain)
	}

	md := New("127.0.0.1:0", mux, WithTLSConfig(&tls.Config{})).Metadata()
	if md["scheme"] != "https" || md[mtls.MetaMode] != mtls.ModeTLS {
		t.Fatalf("WithTLSConfig should advertise https + %s=%s, metadata=%v", mtls.MetaMode, mtls.ModeTLS, md)
	}

	ca := mtlstest.NewCA(t)
	both := New("127.0.0.1:0", mux,
		WithMTLS(ca.Source("spiffe://prod.example.com/svc/web"), nil),
		WithTLSConfig(&tls.Config{}),
	).Metadata()
	if both[mtls.MetaMode] != mtls.ModeMTLS {
		t.Fatalf("WithTLSConfig after WithMTLS must not downgrade, metadata=%v", both)
	}
}
