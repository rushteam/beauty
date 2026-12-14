package botguard

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGatewayFingerprints(t *testing.T) {
	const ja4 = "t13d3112h2_e8f1e7e78f70_6bebaf5329ac"
	const h2 = "3:100;4:10485760;2:0|1048510465|0|m,s,a,p"
	want := GatewayFingerprints{JA4: ja4, HTTP2: fmt.Sprintf("%x", sha256.Sum256([]byte(h2)))}
	option, err := WithTrustedGatewayFingerprints("10.0.0.0/24")
	if err != nil {
		t.Fatal(err)
	}
	headers := func(r *http.Request) {
		r.Header.Set(GatewayJA4Header, ja4)
		r.Header.Set(GatewayHTTP2Header, h2)
		r.Header.Set("X-Forwarded-For", "10.0.0.9")
	}
	cases := []struct {
		name, peer string
		change     func(*http.Request)
		want       GatewayFingerprints
	}{
		{name: "trusted", peer: "10.0.0.9:443", want: want},
		{name: "untrusted with forwarded header", peer: "192.0.2.10:443"},
		{name: "duplicate", peer: "10.0.0.9:443", change: func(r *http.Request) {
			r.Header.Add(GatewayJA4Header, ja4)
		}, want: GatewayFingerprints{HTTP2: want.HTTP2}},
		{name: "missing HTTP2", peer: "10.0.0.9:443", change: func(r *http.Request) {
			r.Header.Del(GatewayHTTP2Header)
		}, want: GatewayFingerprints{JA4: ja4}},
		{name: "bad or oversized", peer: "10.0.0.9:443", change: func(r *http.Request) {
			r.Header.Set(GatewayJA4Header, "-")
			r.Header.Set(GatewayHTTP2Header, strings.Repeat("0", 1024)+"|0|0|m")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			check := func(s *Signals) {
				if s.Gateway != tc.want {
					t.Errorf("gateway signals = %+v, want %+v", s.Gateway, tc.want)
				}
			}
			ruleCalled := false
			g := newGuard(t, option, WithIssueGate(func(_ *http.Request, s *Signals) error {
				check(s)
				return nil
			}), WithRules(Rule{Name: "gateway", Score: 10, Match: func(s *Signals) bool {
				check(s)
				ruleCalled = true
				return s.Gateway == want
			}}))
			r := httptest.NewRequest(http.MethodPost, "/_botguard/token", strings.NewReader("{}"))
			headers(r)
			r.RemoteAddr = tc.peer
			if tc.change != nil {
				tc.change(r)
			}
			rec := httptest.NewRecorder()
			g.TokenHandler().ServeHTTP(rec, r)
			if rec.Code != http.StatusOK {
				t.Fatalf("token status = %d", rec.Code)
			}
			req := signed(t, http.MethodGet, "/api/items", "", issue(t, g, ""), humanPayload(""))
			req.RemoteAddr = tc.peer
			for _, header := range []string{GatewayJA4Header, GatewayHTTP2Header, "X-Forwarded-For"} {
				for _, value := range r.Header.Values(header) {
					req.Header.Add(header, value)
				}
			}
			rec = serve(g, req)
			if rec.Code != http.StatusOK || !ruleCalled {
				t.Fatalf("request status = %d, rule called = %t", rec.Code, ruleCalled)
			}
		})
	}
}
