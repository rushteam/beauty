package resty_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	resty "github.com/rushteam/beauty/pkg/client/http"
	"github.com/rushteam/beauty/pkg/resilience/backoff"
	"github.com/rushteam/beauty/pkg/security/egress"
)

func TestWithEgress(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	retry := backoff.New(backoff.WithMaxRetries(3), backoff.WithBase(300*time.Millisecond))
	blocked := resty.NewHTTPClient(resty.WithEgress(egress.New()), resty.WithRetry(retry))
	start := time.Now()
	_, err := blocked.Get(srv.URL)
	if !errors.Is(err, egress.ErrBlocked) {
		t.Fatalf("环回地址应被拒绝: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Fatalf("被拒绝的请求不应重试, elapsed = %v", elapsed)
	}
	if hits != 0 {
		t.Fatalf("hits = %d", hits)
	}

	allowed := resty.NewHTTPClient(resty.WithEgress(egress.New(egress.WithAllowCIDRs(netip.MustParsePrefix("127.0.0.0/8")))))
	resp, err := allowed.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if hits != 1 {
		t.Fatalf("放行网段后应能访问, hits = %d", hits)
	}
}
