package discover

import (
	"testing"

	"github.com/rushteam/beauty/pkg/security/mtls"
)

func TestGatewayProtocol(t *testing.T) {
	cases := []struct {
		kind string
		meta map[string]string
		want string
	}{
		{"grpc", nil, "GRPC"},
		{"http", nil, "HTTP"},
		{"tcp", nil, "HTTP"},
		{"grpcs", nil, "GRPCS"},
		{"https", nil, "HTTPS"},
		{"grpc", map[string]string{mtls.MetaMode: mtls.ModeTLS}, "GRPCS"},
		{"grpc", map[string]string{mtls.MetaMode: mtls.ModeMTLS}, "GRPCS"},
		{"http", map[string]string{mtls.MetaMode: mtls.ModeMTLS}, "HTTPS"},
		{"http", map[string]string{"scheme": "https"}, "HTTPS"},
		{"http", map[string]string{"scheme": "http"}, "HTTP"},
		{"grpc", map[string]string{mtls.MetaMode: "unknown"}, "GRPC"},
	}
	for _, c := range cases {
		if got := GatewayProtocol(c.kind, c.meta); got != c.want {
			t.Errorf("GatewayProtocol(%q, %v) = %q, want %q", c.kind, c.meta, got, c.want)
		}
	}
}
