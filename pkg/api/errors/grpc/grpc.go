// Package grpcerrors 适配业务错误与 gRPC status。
package grpcerrors

import (
	"context"

	"github.com/rushteam/beauty/pkg/api/errors"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// ToGRPC 将 *Status 转换为 gRPC status error，供 gRPC handler 直接返回。
func ToGRPC(s *errors.Status) error {
	if s == nil {
		return nil
	}
	return grpcstatus.Error(codes.Code(s.Code().GRPCCode()), s.Message())
}

// FromGRPCError 尝试将 gRPC status error 还原为 *Status。
// 若输入不是 gRPC status error，返回 (nil, false)。
func FromGRPCError(err error) (*errors.Status, bool) {
	if err == nil {
		return nil, false
	}
	st, ok := grpcstatus.FromError(err)
	if !ok {
		return nil, false
	}
	return errors.New(errors.CodeFromGRPC(uint32(st.Code())), st.Message()), true
}

// GRPCUnaryServerInterceptor 将 handler 返回的 *Status 自动转换为 gRPC status error。
// 业务代码直接 return errors.NotFound("user not found")，无需手动调 ToGRPC。
func GRPCUnaryServerInterceptor(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	resp, err := handler(ctx, req)
	if err != nil {
		if s, ok := errors.FromError(err); ok {
			return resp, ToGRPC(s)
		}
	}
	return resp, err
}

// GRPCStreamServerInterceptor 与 GRPCUnaryServerInterceptor 对应的 stream 版本。
func GRPCStreamServerInterceptor(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	err := handler(srv, ss)
	if err != nil {
		if s, ok := errors.FromError(err); ok {
			return ToGRPC(s)
		}
	}
	return err
}
