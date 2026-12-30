package grpcserver

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

// 模拟监听成功后 Accept 返回不可恢复的错误。
type failedListener struct{ err error }

func (l failedListener) Accept() (net.Conn, error) { return nil, l.err }
func (failedListener) Close() error                { return nil }
func (failedListener) Addr() net.Addr              { return &net.TCPAddr{} }

func TestServeReturnsAcceptError(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	want := errors.New("accept failed")
	s := New("127.0.0.1:0", nil)
	if err := s.serve(ctx, failedListener{want}); !errors.Is(err, want) || ctx.Err() != nil {
		t.Fatalf("serve = %v, context = %v", err, ctx.Err())
	}
}
