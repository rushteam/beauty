package httpui_test

import (
	"context"
	"encoding/json"
	"iter"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/llm/agent/agenttest"
	"github.com/rushteam/beauty/contrib/llm/agent/checkpoint"
	"github.com/rushteam/beauty/contrib/llm/agent/httpui"
)

func TestPageAndReplayCursor(t *testing.T) {
	store := agent.NewMemoryCheckpointStore()
	h := &httpui.Handler{Store: store}
	for _, typ := range []checkpoint.Type{checkpoint.TypeRunStarted, checkpoint.TypeRunStep, checkpoint.TypeRunCompleted} {
		if err := store.AppendEvents(context.Background(), "demo", checkpoint.NewEvent(typ, "demo")); err != nil {
			t.Fatal(err)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/events/page?run_id=demo&after=1&limit=1", nil))
	var page checkpoint.EventPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || page.Cursor != 2 || !page.HasMore ||
		len(page.Events) != 1 || page.Events[0].Sequence != 2 || page.Events[0].Type != checkpoint.TypeRunStep {
		t.Fatalf("page: %s, %v", rec.Body.String(), err)
	}

	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/events?run_id=demo&after=1&follow=true", nil)
	req.Header.Set("Last-Event-ID", "2")
	h.ServeHTTP(rec, req)
	body := rec.Body.String()
	if !strings.Contains(body, "id: 3\nevent: run.completed") || strings.Contains(body, "id: 2") {
		t.Fatalf("reconnected stream: %s", body)
	}
	rec = httptest.NewRecorder()
	req.Header.Set("Last-Event-ID", "3")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("finished event stream: %d", rec.Code)
	}
}

type disconnectWriter struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (w disconnectWriter) Flush() {
	w.ResponseRecorder.Flush()
	w.cancel()
}

func TestRunContinuesAfterSSEDisconnect(t *testing.T) {
	store := agent.NewMemoryCheckpointStore()
	model := agenttest.NewResponseBuilder().AddText("done").Build()
	runner := agenttest.NewRunner(model)
	runner.Store = store
	h := &httpui.Handler{Agent: runner, Store: store}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/run", strings.NewReader(`{"model":"m"}`)).WithContext(ctx)
	h.ServeHTTP(disconnectWriter{rec, cancel}, req)
	var first checkpoint.Event
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if data, ok := strings.CutPrefix(line, "data: "); ok {
			if err := json.Unmarshal([]byte(data), &first); err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	if first.RunID == "" || first.Sequence == 0 || ctx.Err() == nil {
		t.Fatalf("missing cursor before disconnect: %s", rec.Body.String())
	}
	reconnect := httptest.NewRequest(http.MethodGet, "/events?follow=true&run_id="+first.RunID, nil)
	reconnect.Header.Set("Last-Event-ID", strconv.Itoa(first.Sequence))
	replay := httptest.NewRecorder()
	h.ServeHTTP(replay, reconnect)
	if !strings.Contains(replay.Body.String(), "event: run.completed") {
		t.Fatalf("run stopped at disconnect: %s", replay.Body.String())
	}
	events, err := store.LoadEvents(context.Background(), first.RunID)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[checkpoint.Type]int{}
	for _, event := range events {
		counts[event.Type]++
	}
	for _, typ := range []checkpoint.Type{first.Type, checkpoint.TypeRunCompleted} {
		if counts[typ] != 1 {
			t.Fatalf("duplicate events from Runner and HTTP: %+v", counts)
		}
	}
}

type liveAgent struct {
	stubAgent
	finish <-chan struct{}
}

func (a liveAgent) Run(ctx context.Context, _ llm.Request, _ ...agent.Option) iter.Seq2[agent.Event, error] {
	return func(yield func(agent.Event, error) bool) {
		if !yield(agent.Event{Type: agent.EventStep, RunID: "live"}, nil) {
			return
		}
		select {
		case <-ctx.Done():
			yield(agent.Event{Type: agent.EventError, RunID: "live"}, ctx.Err())
		case <-a.finish:
			yield(agent.Event{Type: agent.EventFinal, RunID: "live"}, nil)
		}
	}
}

type signalWriter struct {
	*httptest.ResponseRecorder
	flushed chan<- struct{}
}

func (w signalWriter) Flush() {
	w.ResponseRecorder.Flush()
	select {
	case w.flushed <- struct{}{}:
	default:
	}
}

func TestFollowReceivesLiveEvents(t *testing.T) {
	store := agent.NewMemoryCheckpointStore()
	finish := make(chan struct{})
	h := &httpui.Handler{Agent: liveAgent{finish: finish}, Store: store}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	startFlushed, followFlushed := make(chan struct{}, 1), make(chan struct{}, 1)
	runDone, followDone := make(chan struct{}), make(chan struct{})
	run := httptest.NewRecorder()
	replay := httptest.NewRecorder()
	go func() {
		defer close(runDone)
		h.ServeHTTP(signalWriter{run, startFlushed}, httptest.NewRequest(http.MethodPost, "/run", strings.NewReader(`{}`)).WithContext(ctx))
	}()
	select {
	case <-startFlushed:
	case <-ctx.Done():
		t.Fatal("initial run emitted no event")
	}
	go func() {
		defer close(followDone)
		h.ServeHTTP(signalWriter{replay, followFlushed}, httptest.NewRequest(http.MethodGet, "/events?run_id=live&after=1&follow=true", nil).WithContext(ctx))
	}()
	select {
	case <-followFlushed:
	case <-ctx.Done():
		t.Fatal("SSE subscriber did not connect")
	}
	close(finish)
	<-runDone
	<-followDone
	if body := replay.Body.String(); !strings.Contains(body, "id: 2\nevent: run.completed") || strings.Contains(body, "id: 1") {
		t.Fatalf("subscriber received: %s", body)
	}
}

func TestApprovalEventsKeepSameCursorAfterContinue(t *testing.T) {
	store := agent.NewMemoryCheckpointStore()
	tool := agent.Func("approve", "", nil, func(context.Context, json.RawMessage) (string, error) {
		return "approved", nil
	})
	tool.Permission = agent.PermitAsk
	model := agenttest.NewResponseBuilder().AddToolCall("call-1", "approve", "{}").
		NewTurn().AddText("done").Build()
	runner := agenttest.NewRunner(model, tool)
	runner.Store = store
	h := &httpui.Handler{Agent: runner, Store: store}

	paused := httptest.NewRecorder()
	h.ServeHTTP(paused, httptest.NewRequest(http.MethodPost, "/run", strings.NewReader(`{"model":"m"}`)))
	pause := readLastEvent(t, paused.Body.String())
	if pause.Type != checkpoint.TypeRunPaused || len(pause.Requirements) != 1 || pause.Sequence == 0 {
		t.Fatalf("pause event: %+v", pause)
	}
	resolutions, err := json.Marshal(httpui.ContinueRequest{
		RunID: pause.RunID, Resolutions: []agent.Resolution{{ID: "call-1", Approved: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	continued := httptest.NewRecorder()
	h.ServeHTTP(continued, httptest.NewRequest(http.MethodPost, "/continue", strings.NewReader(string(resolutions))))
	complete := readLastEvent(t, continued.Body.String())
	if complete.Type != checkpoint.TypeRunCompleted || complete.RunID != pause.RunID || complete.Sequence <= pause.Sequence {
		t.Fatalf("completion event: %+v", complete)
	}
	req := httptest.NewRequest(http.MethodGet, "/events?follow=true&run_id="+pause.RunID, nil)
	req.Header.Set("Last-Event-ID", strconv.Itoa(pause.Sequence))
	replay := httptest.NewRecorder()
	h.ServeHTTP(replay, req)
	if body := replay.Body.String(); !strings.Contains(body, "event: run.resumed") ||
		!strings.Contains(body, "event: run.completed") || strings.Contains(body, "event: run.paused") {
		t.Fatalf("replay after approval: %s", body)
	}
}

func TestChainRecordsTerminalEventOnce(t *testing.T) {
	store := agent.NewMemoryCheckpointStore()
	runner := agenttest.NewRunner(agenttest.NewResponseBuilder().AddText("child result").Build())
	runner.Store = store
	chain := &agent.Chain{Store: store, Steps: []agent.ChainStep{{Runner: runner}}}
	h := &httpui.Handler{Agent: chain, Store: store}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/run", strings.NewReader(`{"model":"m"}`)))
	final := readLastEvent(t, rec.Body.String())
	if final.Type != checkpoint.TypeRunCompleted || final.Response == nil || final.Response.Content != "child result" {
		t.Fatalf("chain final: %+v", final)
	}
	page, err := checkpoint.ReadEventPage(context.Background(), store, final.RunID, 0, 100)
	if err != nil || len(page.Events) == 0 {
		t.Fatalf("chain checkpoint missing: %+v, %v", page, err)
	}
	completed := 0
	for _, ev := range page.Events {
		if ev.Type == checkpoint.TypeRunCompleted {
			completed++
		}
	}
	if completed != 1 || page.Cursor != final.Sequence {
		t.Fatalf("expected a single chain terminal event at %d, got %+v", final.Sequence, page)
	}
}

func readLastEvent(t *testing.T, body string) checkpoint.Event {
	t.Helper()
	var last checkpoint.Event
	for _, line := range strings.Split(body, "\n") {
		if data, ok := strings.CutPrefix(line, "data: "); ok {
			last = checkpoint.Event{}
			if err := json.Unmarshal([]byte(data), &last); err != nil {
				t.Fatal(err)
			}
		}
	}
	return last
}
