package grpcserver

import (
	"context"
	"crypto/tls"
	"testing"

	"github.com/rushteam/beauty/pkg/security/mtls"
	"github.com/rushteam/beauty/pkg/security/mtls/mtlstest"
)

func TestWithMTLS_Metadata(t *testing.T) {
	ca := mtlstest.NewCA(t)

	s := New("127.0.0.1:0", nil, WithMTLS(ca.Source("spiffe://prod.example.com/svc/user"), nil))
	if s.Metadata()[mtls.MetaMode] != mtls.ModeMTLS {
		t.Fatalf("missing %s, metadata=%v", mtls.MetaMode, s.Metadata())
	}
	if got := s.Metadata()[mtls.MetaIdentity]; got != "spiffe://prod.example.com/svc/user" {
		t.Fatalf("%s = %q", mtls.MetaIdentity, got)
	}

	plain := New("127.0.0.1:0", nil, WithMTLS(ca.Source("", "user.internal"), nil))
	if plain.Metadata()[mtls.MetaMode] != mtls.ModeMTLS {
		t.Fatal("mTLS mode should be advertised even without SPIFFE ID")
	}
	if _, ok := plain.Metadata()[mtls.MetaIdentity]; ok {
		t.Fatal("identity must not be advertised when certificate has no SPIFFE ID")
	}
}

func TestWithTLS_AdvertisesMode(t *testing.T) {
	if _, ok := New("127.0.0.1:0", nil).Metadata()[mtls.MetaMode]; ok {
		t.Fatal("plaintext server must not advertise a TLS mode")
	}
	if got := New("127.0.0.1:0", nil, WithTLSConfig(&tls.Config{})).Metadata()[mtls.MetaMode]; got != mtls.ModeTLS {
		t.Fatalf("WithTLSConfig: %s = %q, want %q", mtls.MetaMode, got, mtls.ModeTLS)
	}

	ca := mtlstest.NewCA(t)
	s := New("127.0.0.1:0", nil,
		WithMTLS(ca.Source("spiffe://prod.example.com/svc/user"), nil),
		WithTLSConfig(&tls.Config{}),
	)
	if got := s.Metadata()[mtls.MetaMode]; got != mtls.ModeMTLS {
		t.Fatalf("WithTLSConfig after WithMTLS must not downgrade: %s = %q", mtls.MetaMode, got)
	}
}

func TestPeerCertificate_NoPeer(t *testing.T) {
	if _, ok := PeerCertificate(context.Background()); ok {
		t.Fatal("context without peer should report no certificate")
	}
	if _, ok := PeerID(context.Background()); ok {
		t.Fatal("context without peer should report no ID")
	}
}
