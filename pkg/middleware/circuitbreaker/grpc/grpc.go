// Package grpccircuitbreaker 提供熔断器的 gRPC 拦截器与错误转换。
package grpccircuitbreaker

import (
	"context"

	"github.com/rushteam/beauty/pkg/middleware/circuitbreaker"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// UnaryServerInterceptor 返回一个 gRPC 一元服务器拦截器，用于熔断
func UnaryServerInterceptor(cb *circuitbreaker.CircuitBreaker) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		return cb.Execute(func() (any, error) {
			return handler(ctx, req)
		})
	}
}

// UnaryClientInterceptor 返回一个 gRPC 一元客户端拦截器，用于熔断
func UnaryClientInterceptor(cb *circuitbreaker.CircuitBreaker) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		return cb.Call(func() error {
			return invoker(ctx, method, req, reply, cc, opts...)
		})
	}
}

// StreamServerInterceptor 返回一个 gRPC 流服务器拦截器，用于熔断
func StreamServerInterceptor(cb *circuitbreaker.CircuitBreaker) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		return cb.Call(func() error {
			return handler(srv, ss)
		})
	}
}

// StreamClientInterceptor 返回一个 gRPC 流客户端拦截器，用于熔断
func StreamClientInterceptor(cb *circuitbreaker.CircuitBreaker) grpc.StreamClientInterceptor {
	return func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		var clientStream grpc.ClientStream
		err := cb.Call(func() error {
			var err error
			clientStream, err = streamer(ctx, desc, cc, method, opts...)
			return err
		})
		return clientStream, err
	}
}

// IsCircuitBreakerError 检查错误是否为熔断器相关错误
func IsCircuitBreakerError(err error) bool {
	if err == circuitbreaker.ErrCircuitBreakerOpen || err == circuitbreaker.ErrTooManyRequests {
		return true
	}

	// 检查 gRPC 状态码
	if st, ok := status.FromError(err); ok {
		return st.Code() == codes.Unavailable &&
			(st.Message() == circuitbreaker.ErrCircuitBreakerOpen.Error() ||
				st.Message() == circuitbreaker.ErrTooManyRequests.Error())
	}

	return false
}

// WrapCircuitBreakerError 将熔断器错误包装为 gRPC 错误
func WrapCircuitBreakerError(err error) error {
	if err == circuitbreaker.ErrCircuitBreakerOpen || err == circuitbreaker.ErrTooManyRequests {
		return status.Error(codes.Unavailable, err.Error())
	}
	return err
}
