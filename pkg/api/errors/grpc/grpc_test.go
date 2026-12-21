package grpcerrors_test

import (
	"testing"

	"github.com/rushteam/beauty/pkg/api/errors"
	"github.com/rushteam/beauty/pkg/api/errors/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// ---- gRPC 转换 ----

func TestToGRPC(t *testing.T) {
	grpcErr := grpcerrors.ToGRPC(errors.NotFound("user not found"))
	st, ok := grpcstatus.FromError(grpcErr)
	if !ok {
		t.Fatal("ToGRPC should produce a gRPC status error")
	}
	if st.Code() != codes.NotFound {
		t.Errorf("gRPC code: want NotFound got %v", st.Code())
	}
	if st.Message() != "user not found" {
		t.Errorf("gRPC message: want 'user not found' got %q", st.Message())
	}
}

func TestFromGRPCError(t *testing.T) {
	grpcErr := grpcstatus.Error(codes.NotFound, "item missing")
	s, ok := grpcerrors.FromGRPCError(grpcErr)
	if !ok {
		t.Fatal("FromGRPCError should succeed for gRPC status error")
	}
	if s.Code() != errors.CodeNotFound {
		t.Errorf("Code: want CodeNotFound got %v", s.Code())
	}
	if s.Message() != "item missing" {
		t.Errorf("Message: want 'item missing' got %q", s.Message())
	}
}

const codeDataLost errors.Code = 15001

func init() {
	errors.Register(codeDataLost, 500, uint32(codes.DataLoss), "data lost")
}

func TestFromGRPCErrorUsesRegisteredCode(t *testing.T) {
	s, ok := grpcerrors.FromGRPCError(grpcstatus.Error(codes.DataLoss, "data lost"))
	if !ok || s.Code() != codeDataLost {
		t.Fatalf("gRPC 状态应映射为注册的业务码 %d，得到 %v", codeDataLost, s)
	}

	s, ok = grpcerrors.FromGRPCError(grpcstatus.Error(codes.Unknown, "unknown"))
	if !ok || s.Code() != errors.CodeInternal {
		t.Fatalf("未注册的 gRPC 状态应映射为 CodeInternal，得到 %v", s)
	}
}
