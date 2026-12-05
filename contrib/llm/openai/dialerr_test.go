package openai

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"

	"github.com/rushteam/beauty/contrib/llm"
)

// 出站拦截(如 pkg/security/egress)在拨号阶段返回哨兵错误,provider 必须保留错误链,
// 调用方才能 errors.Is(err, egress.ErrBlocked) 区分"被策略拒绝"与普通网络故障。
func TestDialErrorChainPreserved(t *testing.T) {
	errDenied := errors.New("denied")
	hc := &http.Client{Transport: &http.Transport{
		DialContext: func(_ context.Context, network, _ string) (net.Conn, error) {
			return nil, &net.OpError{Op: "dial", Net: network, Err: errDenied}
		},
	}}
	c := New("k", WithBaseURL("http://example.invalid/v1"), WithHTTPClient(hc))
	req := llm.Request{Model: "m", Messages: []llm.Message{{Role: llm.User, Content: "x"}}}

	if _, err := c.Generate(context.Background(), req); !errors.Is(err, errDenied) {
		t.Fatalf("Generate err = %v", err)
	}
	for _, err := range c.Stream(context.Background(), req) {
		if !errors.Is(err, errDenied) {
			t.Fatalf("Stream err = %v", err)
		}
		break
	}
}
