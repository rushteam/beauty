package llmservice

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/llm/agent/checkpoint"
)

type cancelAgent struct {
	agent.Agent
	id string
}

func (c *cancelAgent) Cancel(_ context.Context, id string) error { c.id = id; return nil }

func TestRunControl(t *testing.T) {
	ctx := t.Context()
	store := agent.NewMemoryCheckpointStore()
	a := &cancelAgent{}
	s := New("demo", a, WithStore(store))
	if _, err := s.Inspect(ctx, "x"); !errors.Is(err, ErrNoEvents) {
		t.Fatal(err)
	}
	appendEvent := func(kind checkpoint.Type) {
		t.Helper()
		if err := store.AppendEvents(ctx, "x", checkpoint.Event{Type: kind, RunID: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	appendEvent(checkpoint.TypeRunStarted)
	info, err := s.Inspect(ctx, "x")
	if err != nil || info.Cursor != 1 || info.LastEvent != checkpoint.TypeRunStarted {
		t.Fatal(info, err)
	}
	waitCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.Wait(waitCtx, "x"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	appendEvent(checkpoint.TypeRunPaused)
	if v, err := s.Wait(ctx, "x"); err != nil || v.Cursor != 2 {
		t.Fatal(v, err)
	}
	appendEvent(checkpoint.TypeRunResumed)
	appendEvent(checkpoint.TypeRunCompleted)
	h := s.Attach(func(_ context.Context, id string) bool { return id == "x" })
	for _, q := range []string{"y", "x&run_id=y", "x"} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/attach?run_id="+q, nil)
		req.Header.Set("Last-Event-ID", "3")
		h.ServeHTTP(w, req)
		if q != "x" {
			if w.Code != 403 {
				t.Fatal(w.Code)
			}
			continue
		}
		if w.Code != 200 || strings.Contains(w.Body.String(), "run.started") || !strings.Contains(w.Body.String(), "run.completed") {
			t.Fatal(w.Code, w.Body)
		}
	}
	if a.id != "" {
		t.Fatal("unexpected cancellation")
	}
	if err := s.Cancel(ctx, "x"); err != nil || a.id != "x" {
		t.Fatal(a.id, err)
	}
}

type brokenLog struct{ *agent.MemoryCheckpointStore }

func (brokenLog) LoadEventPage(context.Context, string, int, int) (checkpoint.EventPage, error) {
	return checkpoint.EventPage{}, errors.New("private store details")
}

func TestAttachBoundaries(t *testing.T) {
	store := agent.NewMemoryCheckpointStore()
	if err := store.AppendEvents(t.Context(), "x", checkpoint.Event{RunID: "x", Type: checkpoint.TypeRunStarted}, checkpoint.Event{RunID: "x", Type: checkpoint.TypeRunCompleted}); err != nil {
		t.Fatal(err)
	}
	svc := New("demo", nil, WithStore(store))
	allow := func(context.Context, string) bool { return true }
	for _, tc := range []struct {
		query string
		code  int
	}{
		{"?run_id=x&after=2", 204}, {"?run_id=x&after=3", 400}, {"?run_id=x&after=-1", 400}, {"?run_id=x&after=%zz", 400}, {"?run_id=x&after=0&after=2", 400}, {"?run_id=x&limit=501", 400}, {"?run_id=missing", 404},
	} {
		w := httptest.NewRecorder()
		svc.Attach(allow).ServeHTTP(w, httptest.NewRequest("GET", "/attach"+tc.query, nil))
		if w.Code != tc.code {
			t.Errorf("%s got %d, want %d", tc.query, w.Code, tc.code)
		}
	}
	w := httptest.NewRecorder()
	New("bad", nil, WithStore(brokenLog{store})).Attach(allow).ServeHTTP(w, httptest.NewRequest("GET", "/attach?run_id=x", nil))
	if w.Code != 500 || strings.Contains(w.Body.String(), "private") {
		t.Errorf("store failure exposed %d %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	svc.Attach(func(context.Context, string) bool { return !strings.Contains(w.Body.String(), "run.started") }).ServeHTTP(w, httptest.NewRequest("GET", "/attach?run_id=x", nil))
	if !strings.Contains(w.Body.String(), "run.started") || strings.Contains(w.Body.String(), "run.completed") {
		t.Error("event access not rechecked")
	}
}

func TestCanceledRunControl(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	a := &cancelAgent{}
	svc := New("test", a, WithStore(agent.NewMemoryCheckpointStore()))
	if err := svc.Cancel(ctx, "x"); !errors.Is(err, context.Canceled) || a.id != "" {
		t.Error(err, a.id)
	}
	if _, err := svc.Inspect(ctx, "x"); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
}

func TestDetachDoesNotCancelRun(t *testing.T) {
	store := agent.NewMemoryCheckpointStore()
	a := &cancelAgent{}
	svc := New("test", a, WithStore(store))
	if err := store.AppendEvents(t.Context(), "x", checkpoint.Event{Type: checkpoint.TypeRunStarted, RunID: "x"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		svc.Attach(func(context.Context, string) bool { return true }).ServeHTTP(cancelWriter{w, cancel}, httptest.NewRequestWithContext(ctx, "GET", "/attach?run_id=x", nil))
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("attach did not stop")
	}
	if !strings.Contains(w.Body.String(), "run.started") || ctx.Err() != context.Canceled || a.id != "" {
		t.Fatal(w.Body, ctx.Err(), a.id)
	}
	if err := store.AppendEvents(t.Context(), "x", checkpoint.Event{Type: checkpoint.TypeRunError, RunID: "x"}); err != nil {
		t.Fatal(err)
	}
	info, err := svc.Wait(t.Context(), "x")
	if err != nil || info.LastEvent != checkpoint.TypeRunError || info.Cursor != 2 {
		t.Fatal(info, err)
	}
}

type cancelWriter struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (w cancelWriter) Flush() {
	w.ResponseRecorder.Flush()
	if w.Body.Len() > 0 {
		w.cancel()
	}
}
