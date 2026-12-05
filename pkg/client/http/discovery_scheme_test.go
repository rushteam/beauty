package resty

import (
	"testing"

	"github.com/rushteam/beauty/pkg/security/mtls"
	"github.com/rushteam/beauty/pkg/service/discover"
)

func TestToHTTPServiceNode_Scheme(t *testing.T) {
	cases := []struct {
		meta map[string]string
		want string
	}{
		{nil, "http"},
		{map[string]string{mtls.MetaMode: mtls.ModeTLS}, "https"},
		{map[string]string{mtls.MetaMode: mtls.ModeMTLS}, "https"},
		{map[string]string{"scheme": "https"}, "https"},
		{map[string]string{mtls.MetaMode: mtls.ModeTLS, "scheme": "http"}, "http"},
	}
	for _, c := range cases {
		got := toHTTPServiceNode(discover.ServiceInfo{Addr: "10.0.0.1:8080", Metadata: c.meta}).Scheme()
		if got != c.want {
			t.Errorf("metadata %v: scheme = %q, want %q", c.meta, got, c.want)
		}
	}
}
