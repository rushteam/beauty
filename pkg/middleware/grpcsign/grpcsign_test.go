package grpcsign_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/rushteam/beauty/pkg/middleware/grpcsign"
	"github.com/rushteam/beauty/pkg/store/kvstore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

const method = "/projectinfo.ProjectInfo/GetProject"

var key = []byte(strings.Repeat("k", grpcsign.MinKeyLen))

func newSigner(t *testing.T, opts ...grpcsign.Option) *grpcsign.Signer {
	t.Helper()
	s, err := grpcsign.New(key, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestNewRejectsShortKey(t *testing.T) {
	if _, err := grpcsign.New(key[:grpcsign.MinKeyLen-1]); err == nil {
		t.Fatal("short key accepted")
	}
}

func TestSignVerify(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	clock := func() time.Time { return now }
	signer := newSigner(t, grpcsign.WithDomain("projectinfo.ProjectInfo"), grpcsign.WithClock(clock))
	req := wrapperspb.String("project-1")
	header, err := signer.Sign(method, req)
	if err != nil {
		t.Fatal(err)
	}
	if nonce, ok := signer.Verify(method, req, header); !ok || len(nonce) != 32 {
		t.Fatalf("valid signature rejected: %q %t", nonce, ok)
	}
	for name, check := range map[string]func() bool{
		"tampered request": func() bool { _, ok := signer.Verify(method, wrapperspb.String("project-2"), header); return ok },
		"other method":     func() bool { _, ok := signer.Verify("/projectinfo.ProjectInfo/Delete", req, header); return ok },
		"other domain": func() bool {
			_, ok := newSigner(t, grpcsign.WithClock(clock)).Verify(method, req, header)
			return ok
		},
		"other key": func() bool {
			other, _ := grpcsign.New([]byte(strings.Repeat("x", grpcsign.MinKeyLen)), grpcsign.WithDomain("projectinfo.ProjectInfo"), grpcsign.WithClock(clock))
			_, ok := other.Verify(method, req, header)
			return ok
		},
		"expired": func() bool {
			late := newSigner(t, grpcsign.WithDomain("projectinfo.ProjectInfo"), grpcsign.WithClock(func() time.Time { return now.Add(31 * time.Second) }))
			_, ok := late.Verify(method, req, header)
			return ok
		},
		"malformed": func() bool { _, ok := signer.Verify(method, req, "1.2.3"); return ok },
	} {
		if check() {
			t.Errorf("%s: signature accepted", name)
		}
	}
}

// 固定签名格式:跨语言/跨服务实现依赖它,改动须同时升级所有对端。
func TestSignatureFormatIsStable(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	signer := newSigner(t, grpcsign.WithDomain("projectinfo.ProjectInfo"), grpcsign.WithClock(func() time.Time { return now }))
	req := wrapperspb.String("project-1")
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	prefix := "1800000000." + strings.Repeat("ab", 16)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("projectinfo.ProjectInfo\n" + method + "\n" + prefix + "\n"))
	mac.Write(data)
	header := prefix + "." + hex.EncodeToString(mac.Sum(nil))
	if nonce, ok := signer.Verify(method, req, header); !ok || nonce != strings.Repeat("ab", 16) {
		t.Fatalf("hand-built signature rejected: %q %t", nonce, ok)
	}
}

func TestInterceptorsRejectReplay(t *testing.T) {
	signer := newSigner(t, grpcsign.WithHeader("X-Project-Signature"))
	if signer.Header() != "x-project-signature" {
		t.Fatalf("header = %q", signer.Header())
	}
	req := wrapperspb.String("project-1")
	var outgoing metadata.MD
	err := signer.UnaryClientInterceptor()(t.Context(), method, req, nil, nil,
		func(ctx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
			outgoing, _ = metadata.FromOutgoingContext(ctx)
			return nil
		})
	if err != nil || len(outgoing.Get(signer.Header())) != 1 {
		t.Fatalf("client interceptor: %v %v", err, outgoing)
	}

	server := signer.UnaryServerInterceptor(kvstore.NewMemory())
	info := &grpc.UnaryServerInfo{FullMethod: method}
	call := func(md metadata.MD, message any) error {
		_, err := server(metadata.NewIncomingContext(t.Context(), md), message, info, func(context.Context, any) (any, error) { return "ok", nil })
		return err
	}
	if err := call(outgoing, req); err != nil {
		t.Fatalf("first call rejected: %v", err)
	}
	for name, err := range map[string]error{
		"replay":    call(outgoing, req),
		"missing":   call(metadata.MD{}, req),
		"tampered":  call(outgoing, wrapperspb.String("project-2")),
		"duplicate": call(metadata.Join(outgoing, outgoing), req),
	} {
		if status.Code(err) != codes.Unauthenticated {
			t.Errorf("%s: got %v, want Unauthenticated", name, err)
		}
	}
}
