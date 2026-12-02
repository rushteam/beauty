package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"testing"
	"time"
)

// hangAfter 先产出 deltas,然后阻塞直到 ctx 取消,再把 ctx 错误交给调用方(模拟 HTTP 读被取消)。
func hangAfter(deltas ...string) *namedClient {
	return &namedClient{
		streamFn: func(ctx context.Context, _ Request) iter.Seq2[Chunk, error] {
			return func(yield func(Chunk, error) bool) {
				for _, d := range deltas {
					if !yield(Chunk{Delta: d}, nil) {
						return
					}
				}
				<-ctx.Done()
				yield(Chunk{}, ctx.Err())
			}
		},
	}
}

func TestStallTimeout_PartialThenStall(t *testing.T) {
	c := StallTimeout(hangAfter("a", "b"), 30*time.Millisecond)
	var got []string
	var gotErr error
	for chunk, err := range c.Stream(context.Background(), Request{}) {
		if err != nil {
			gotErr = err
			break
		}
		got = append(got, chunk.Delta)
	}
	if len(got) != 2 {
		t.Fatalf("deltas = %v, want [a b]", got)
	}
	if !errors.Is(gotErr, ErrStreamStalled) {
		t.Fatalf("err = %v, want ErrStreamStalled", gotErr)
	}
}

func TestStallTimeout_BeforeFirstChunkIsRetried(t *testing.T) {
	calls := 0
	inner := &namedClient{
		streamFn: func(ctx context.Context, req Request) iter.Seq2[Chunk, error] {
			calls++
			if calls == 1 {
				return hangAfter().streamFn(ctx, req)
			}
			return func(yield func(Chunk, error) bool) { yield(Chunk{Delta: "ok"}, nil) }
		},
	}
	c := Retry(StallTimeout(inner, 20*time.Millisecond), 2, time.Millisecond)
	resp, err := Collect(c.Stream(context.Background(), Request{}))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "ok" || calls != 2 {
		t.Fatalf("content=%q calls=%d", resp.Content, calls)
	}
}

func TestStallTimeout_SlowConsumerNotCounted(t *testing.T) {
	inner := &namedClient{
		streamFn: func(_ context.Context, _ Request) iter.Seq2[Chunk, error] {
			return func(yield func(Chunk, error) bool) {
				for _, d := range []string{"a", "b", "c"} {
					if !yield(Chunk{Delta: d}, nil) {
						return
					}
				}
			}
		},
	}
	c := StallTimeout(inner, 20*time.Millisecond)
	n := 0
	for _, err := range c.Stream(context.Background(), Request{}) {
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		n++
		time.Sleep(40 * time.Millisecond)
	}
	if n != 3 {
		t.Fatalf("chunks = %d, want 3", n)
	}
}

func TestStallTimeout_CallerCancelPassesThrough(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := StallTimeout(hangAfter("a"), time.Hour)
	var gotErr error
	for _, err := range c.Stream(ctx, Request{}) {
		if err != nil {
			gotErr = err
			break
		}
		cancel()
	}
	if !errors.Is(gotErr, context.Canceled) || errors.Is(gotErr, ErrStreamStalled) {
		t.Fatalf("err = %v, want context.Canceled", gotErr)
	}
}

func TestIsTransient(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{nil, false},
		{context.Canceled, false},
		{fmt.Errorf("wrap: %w", context.DeadlineExceeded), false},
		{fmt.Errorf("x: %w", ErrStreamStalled), true},
		{io.ErrUnexpectedEOF, true},
		{errors.New("openai: status 429 Too Many Requests"), true},
		{errors.New("openai: status 503 Service Unavailable: busy"), true},
		{errors.New("gemini: HTTP 502: bad"), true},
		{errors.New(`anthropic stream error: {"type":"overloaded_error"}`), true},
		{errors.New("read tcp: connection reset by peer"), true},
		{errors.New("openai: status 400 Bad Request: max_tokens must be <= 500"), false},
		{errors.New("openai: status 401 Unauthorized"), false},
		{errors.New("context_length_exceeded"), false},
		{errors.New("status 5000 weird"), false},
	}
	for _, c := range cases {
		if got := IsTransient(c.err); got != c.want {
			t.Errorf("IsTransient(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}
