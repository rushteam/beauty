package webhook

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rushteam/beauty/pkg/security/egress"
)

func TestWithHTTPClient_EgressBlocksInternal(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer srv.Close()

	var mu sync.Mutex
	var gotErr error
	n := New(
		WithHTTPClient(egress.New().Client(0)),
		WithTimeout(time.Second), // 只改超时,不能冲掉受限的传输层
		WithRetries(0),
		WithErrorHandler(func(_ Endpoint, _ Event, err error) { mu.Lock(); gotErr = err; mu.Unlock() }),
	)
	if n.client.Timeout != time.Second {
		t.Fatalf("timeout = %s", n.client.Timeout)
	}
	_ = n.Add(Endpoint{URL: srv.URL})
	n.Notify(context.Background(), Event{Type: "t"})

	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return gotErr != nil })
	mu.Lock()
	defer mu.Unlock()
	if !errors.Is(gotErr, egress.ErrBlocked) {
		t.Fatalf("want ErrBlocked, got %v", gotErr)
	}
	if hits.Load() != 0 {
		t.Fatal("被拦截的请求不应到达服务端")
	}
}

func TestWithHTTPClient_KeepsTimeoutWhenUnset(t *testing.T) {
	n := New(WithTimeout(3*time.Second), WithHTTPClient(&http.Client{}))
	if n.client.Timeout != 3*time.Second {
		t.Fatalf("timeout = %s", n.client.Timeout)
	}
}
