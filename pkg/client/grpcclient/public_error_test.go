package grpcclient

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func TestPublicError(t *testing.T) {
	msgs := PublicMessages{Unavailable: "retry later", Unimplemented: "not yet", Internal: "failed"}
	for code, want := range map[codes.Code]string{
		codes.InvalidArgument:    "secret detail",
		codes.NotFound:           "secret detail",
		codes.PermissionDenied:   "secret detail",
		codes.FailedPrecondition: "secret detail",
		codes.AlreadyExists:      "secret detail",
		codes.DeadlineExceeded:   "retry later",
		codes.Unavailable:        "retry later",
		codes.Canceled:           "retry later",
		codes.Unimplemented:      "not yet",
		codes.Internal:           "failed",
		codes.Unknown:            "failed",
	} {
		cause := status.Error(code, "secret detail")
		err := PublicError(cause, msgs)
		if err.Error() != want || !errors.Is(err, cause) {
			t.Errorf("%s: got %q (wraps cause: %t), want %q", code, err, errors.Is(err, cause), want)
		}
	}
	if err := PublicError(errors.New("dial tcp 10.0.0.1:9000: refused"), PublicMessages{}); err.Error() != "service could not complete the request" {
		t.Errorf("non-status error leaked: %q", err)
	}
	if PublicError(nil, msgs) != nil {
		t.Error("nil error was converted")
	}
}

func TestWithCallTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadlines := make(chan time.Duration, 1)
	srv := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		deadline, ok := stream.Context().Deadline()
		if !ok {
			deadlines <- 0
		} else {
			deadlines <- time.Until(deadline)
		}
		return status.Error(codes.Unimplemented, "test")
	}))
	go func() { _ = srv.Serve(ln) }()
	defer srv.Stop()

	conn, err := DialContext(t.Context(), ln.Addr().String(), WithDirect(), WithInsecure(), WithCallTimeout(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.Invoke(context.Background(), "/test.Service/Call", wrapperspb.String("x"), &wrapperspb.StringValue{})
	if d := <-deadlines; d <= 0 || d > time.Second {
		t.Fatalf("server saw deadline %v, want within 1s", d)
	}
}
