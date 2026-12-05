package mcp_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"

	"github.com/rushteam/beauty/contrib/mcp"
)

// 出站拦截(如 pkg/security/egress)在拨号阶段返回哨兵错误,DialHTTP 必须保留错误链,
// 调用方才能 errors.Is(err, egress.ErrBlocked) 识别"用户配置的 MCP 地址被策略拒绝"。
func TestDialHTTPErrorChainPreserved(t *testing.T) {
	errDenied := errors.New("denied")
	hc := &http.Client{Transport: &http.Transport{
		DialContext: func(_ context.Context, network, _ string) (net.Conn, error) {
			return nil, &net.OpError{Op: "dial", Net: network, Err: errDenied}
		},
	}}
	_, err := mcp.DialHTTP(context.Background(), "x", "http://example.invalid/mcp", mcp.WithHTTPClient(hc))
	if !errors.Is(err, errDenied) {
		t.Fatalf("err = %v", err)
	}
}
