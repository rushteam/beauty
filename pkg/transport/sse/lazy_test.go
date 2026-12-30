package sse

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestLazyStartBeforeWrite(t *testing.T) {
	failure := errors.New("private error")
	for _, tc := range []struct {
		name string
		opts []Option
		code int
		body string
	}{
		{"default", nil, 500, "Internal Server Error\n"},
		{"custom", []Option{WithBeforeStartErrorHandler(func(w http.ResponseWriter, r *http.Request, err error) {
			if err != failure || r.URL.Path != "/events" {
				t.Errorf("request=%v err=%v", r, err)
			}
			http.Error(w, "unavailable", 503)
		})}, 503, "unavailable\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			Stream(func(*http.Request) (<-chan Event, func(), error) {
				if rec.Flushed || len(rec.Header()) != 0 {
					t.Fatal("response already started")
				}
				return nil, nil, failure
			}, append(tc.opts, WithLazyStart())...)(rec, httptest.NewRequest("GET", "/events", nil))
			if rec.Code != tc.code || rec.Body.String() != tc.body || rec.Header().Get("X-Accel-Buffering") != "" {
				t.Fatalf("response = %+v", rec)
			}
		})
	}
}

func TestLazyStartStreamError(t *testing.T) {
	for _, comment := range []bool{true, false} {
		rec := httptest.NewRecorder()
		Handler(func(_ *http.Request, sink Sink) error {
			if comment {
				_ = sink.Comment("ping")
			} else {
				_ = sink.Send(Event{Data: "hello"})
			}
			if !rec.Flushed || rec.Result().Header.Get("Content-Type") != "text/event-stream" {
				t.Fatal("first write did not start SSE")
			}
			return errors.New("private")
		}, WithLazyStart(), WithStreamErrorHandler(func(_ *http.Request, s Sink, _ error) {
			_ = s.Send(Event{Event: "error", Data: "public"})
		}))(rec, httptest.NewRequest("GET", "/", nil))
		if rec.Code != 200 || strings.Contains(rec.Body.String(), "private") || !strings.HasSuffix(rec.Body.String(), "event: error\ndata: public\n\n") {
			t.Fatal(rec.Body.String())
		}
	}
}

type countingWriter struct {
	*httptest.ResponseRecorder
	headers int
}

func (w *countingWriter) WriteHeader(status int) {
	w.headers++
	w.ResponseRecorder.WriteHeader(status)
}

func TestLazyStartConcurrentWrites(t *testing.T) {
	rec := &countingWriter{ResponseRecorder: httptest.NewRecorder()}
	Handler(func(_ *http.Request, sink Sink) error {
		var wg sync.WaitGroup
		for range 32 {
			wg.Go(func() { _ = sink.Send(Event{Data: "x"}) })
			wg.Go(func() { _ = sink.Comment("ping") })
		}
		wg.Wait()
		return nil
	}, WithLazyStart())(rec, httptest.NewRequest("GET", "/", nil))
	if rec.headers != 1 || strings.Count(rec.Body.String(), "\n\n") != 64 {
		t.Fatalf("headers=%d body=%q", rec.headers, rec.Body.String())
	}
}

func TestLazyStartEmptyAndCanceled(t *testing.T) {
	rec := &countingWriter{ResponseRecorder: httptest.NewRecorder()}
	ctx, cancel := context.WithCancel(t.Context())
	Handler(func(*http.Request, Sink) error {
		cancel()
		return ctx.Err()
	}, WithLazyStart())(rec, httptest.NewRequestWithContext(ctx, "GET", "/", nil))
	if rec.headers != 0 || rec.Body.Len() != 0 {
		t.Fatal("wrote after cancellation")
	}
	Handler(func(*http.Request, Sink) error { return nil }, WithLazyStart())(rec, httptest.NewRequest("GET", "/", nil))
	if rec.headers != 1 || rec.Header().Get("Content-Type") != "text/event-stream" || rec.Body.Len() != 0 {
		t.Fatal("expected empty event stream")
	}
}

func TestImmediateStartDefault(t *testing.T) {
	rec := httptest.NewRecorder()
	Handler(func(*http.Request, Sink) error {
		if !rec.Flushed {
			t.Fatal("expected eager flush")
		}
		return errors.New("example")
	})(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 200 || rec.Body.String() != ": error: example\n\n" {
		t.Fatal(rec.Body.String())
	}
}
