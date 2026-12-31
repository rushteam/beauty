package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rushteam/beauty/pkg/api/audit"
	"github.com/rushteam/beauty/pkg/api/authz"
)

func fixture(t *testing.T) (*Registry, context.Context, *[]audit.Entry) {
	t.Helper()
	var log []audit.Entry
	auth := authz.NewRBAC().Grant("view", Read, "*").Grant("view", Watch, "events")
	r := New(auth, audit.SinkFunc(func(_ context.Context, e audit.Entry) error { log = append(log, e); return nil }))
	return r, authz.ContextWithSubject(t.Context(), authz.Subject{ID: "viewer", Roles: []string{"view"}}), &log
}

func TestDiscoveryAndAudit(t *testing.T) {
	r, ctx, log := fixture(t)
	schema := json.RawMessage(`{"type":"object"}`)
	m := Method{Name: "status", ReadOnly: true, InputSchema: schema}
	h := func(ctx context.Context, v struct{}) (any, error) { return "ok", nil }
	if err := Register(r, m, h); err != nil {
		t.Fatal(err)
	}
	if Register(r, m, h) == nil {
		t.Fatal("duplicate")
	}
	if err := Register(r, Method{Name: "stop"}, h); err != nil {
		t.Fatal(err)
	}
	schema[0] = '!'
	list := r.List(ctx)
	if len(list) != 1 || list[0].Name != "status" || !json.Valid(list[0].InputSchema) {
		t.Fatal(list)
	}
	list[0].InputSchema[0] = '!'
	if v, err := r.Describe(ctx, "status"); err != nil || !json.Valid(v.InputSchema) {
		t.Fatal(v, err)
	}
	if _, err := r.Describe(ctx, "stop"); err != ErrDenied {
		t.Fatal(err)
	}
	if _, err := r.Call(t.Context(), "status", []byte("{}")); err != ErrDenied {
		t.Fatal(err)
	}
	if _, err := r.Call(ctx, "stop", []byte("{}")); err != ErrDenied {
		t.Fatal(err)
	}
	if _, err := r.Call(ctx, "status", []byte(`{"token":"secret"}`)); err != ErrInvalid {
		t.Fatal(err)
	}
	if v, err := r.Call(ctx, "status", []byte("{}")); err != nil || string(v) != `"ok"` {
		t.Fatal(string(v), err)
	}
	if len(*log) != 4 || (*log)[1].Status != 403 || (*log)[2].Status != 400 || (*log)[3].Status != 200 {
		t.Fatal(*log)
	}
	b, _ := json.Marshal(*log)
	if bytes.Contains(b, []byte("secret")) {
		t.Fatal("audit leaked arguments")
	}
}

func TestHTTP(t *testing.T) {
	r, ctx, _ := fixture(t)
	for _, name := range []string{"panic", "error"} {
		err := r.Register(Method{Name: name, ReadOnly: true}, func(context.Context, json.RawMessage) (any, error) {
			if name == "panic" {
				panic("secret")
			}
			return nil, errors.New("secret")
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	h := r.Handler()
	for _, tc := range []struct {
		method, path, in string
		code             int
	}{
		{"GET", "/methods", "", 200}, {"GET", "/methods/error", "", 200}, {"GET", "/methods/x", "", 403},
		{"POST", "/methods/error", "{}", 500}, {"POST", "/methods/panic", "{}", 500},
		{"POST", "/methods/error", "null", 400}, {"POST", "/methods/error", strings.Repeat("x", MaxInput+1), 400},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(ctx, tc.method, tc.path, strings.NewReader(tc.in)))
		if w.Code != tc.code || strings.Contains(w.Body.String(), "secret") {
			t.Fatal(tc.path, w.Code, w.Body)
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/methods", nil))
	if w.Code != 403 {
		t.Fatal(w.Code)
	}
}

func TestActivities(t *testing.T) {
	r, ctx, _ := fixture(t)
	a, err := NewActivities(r, "activity.list", 1)
	if err != nil {
		t.Fatal(err)
	}
	ch, stop := r.changes.Subscribe(ctx)
	defer stop()
	if err := a.Report(Activity{ID: "a", State: "working"}); err != nil {
		t.Fatal(err)
	}
	if name := <-ch; name != "activity.list" {
		t.Fatal(name)
	}
	if a.Report(Activity{ID: "b", State: "working"}) == nil {
		t.Fatal("limit")
	}
	if err := a.Report(Activity{ID: "a", State: "idle"}); err != nil {
		t.Fatal(err)
	}
	if b, err := r.Call(ctx, "activity.list", []byte("{}")); err != nil || !bytes.Contains(b, []byte("idle")) {
		t.Fatal(string(b), err)
	}
	a.Clear("a")
	if b, err := r.Call(ctx, "activity.list", []byte("{}")); err != nil || string(b) != "[]" {
		t.Fatal(string(b), err)
	}
}

type eventWriter struct {
	*httptest.ResponseRecorder
	onFlush func()
}

func (w eventWriter) Flush() { w.onFlush() }

func TestEventPermissions(t *testing.T) {
	r, ctx, _ := fixture(t)
	for _, name := range []string{"visible", "hidden"} {
		if err := Register(r, Method{Name: name, ReadOnly: name == "visible"}, func(context.Context, struct{}) (any, error) { return nil, nil }); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	rec := httptest.NewRecorder()
	first := true
	w := eventWriter{rec, func() {
		if first {
			first = false
			r.Changed("hidden")
			r.Changed("visible")
		} else if strings.Contains(rec.Body.String(), "visible") {
			cancel()
		}
	}}
	r.Handler().ServeHTTP(w, httptest.NewRequestWithContext(ctx, "GET", "/events", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "visible") || strings.Contains(rec.Body.String(), "hidden") || r.changes.SubscriberCount() != 0 {
		t.Fatal(rec.Code, rec.Body)
	}
}

func TestCallBoundaries(t *testing.T) {
	r, ctx, _ := fixture(t)
	calls := 0
	if err := r.Register(Method{Name: "raw", ReadOnly: true}, func(_ context.Context, in json.RawMessage) (any, error) {
		calls++
		return "ok", nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"\v{}", "{}\u00a0", "{\"a\":\"\xff\"}", "{}{}", "[]", strings.Repeat(" ", MaxInput-1) + "{}"} {
		if _, err := r.Call(ctx, "raw", []byte(bad)); err != ErrInvalid {
			t.Errorf("invalid input length %d accepted, err=%v", len(bad), err)
		}
	}
	canceled, stop := context.WithCancel(ctx)
	stop()
	if _, err := r.Call(canceled, "raw", []byte("{}")); err == nil {
		t.Error("canceled call executed")
	}
	if calls != 0 {
		t.Errorf("%d unexpected dispatches", calls)
	}
	if _, err := r.Call(ctx, "raw", []byte(strings.Repeat(" ", MaxInput-2)+"{}")); err != nil {
		t.Fatal(err)
	}
}

func TestAuditFailure(t *testing.T) {
	_, ctx, _ := fixture(t)
	for _, tc := range []struct {
		name string
		sink audit.Sink
		want error
	}{
		{"nil", nil, ErrDenied}, {"typed nil", audit.SinkFunc(nil), ErrDenied},
		{"error", audit.SinkFunc(func(context.Context, audit.Entry) error { return errors.New("fail") }), nil},
		{"panic", audit.SinkFunc(func(context.Context, audit.Entry) error { panic("sink") }), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := New(authz.NewRBAC().Grant("view", Write, "save"), tc.sink)
			called := false
			if err := Register(r, Method{Name: "save"}, func(context.Context, struct{}) (any, error) { called = true; return nil, nil }); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if recover() != nil {
					t.Errorf("sink panic escaped, dispatched=%v", called)
				}
			}()
			if _, err := r.Call(ctx, "save", []byte("{}")); err != tc.want || called != (tc.want == nil) {
				t.Error(err, called)
			}
		})
	}
}

func TestConcurrentActivities(t *testing.T) {
	_, ctx, _ := fixture(t)
	r := New(authz.NewRBAC().Grant("view", Read, "*"), audit.SinkFunc(func(context.Context, audit.Entry) error { return nil }))
	a, err := NewActivities(r, "activity", 8)
	if err != nil {
		t.Fatal(err)
	}
	_, stop := r.changes.Subscribe(ctx)
	defer stop()
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			id := fmt.Sprint(i)
			for j := range 32 {
				if err := a.Report(Activity{ID: id, State: "working", Current: int64(j)}); err != nil {
					t.Error(err)
					return
				}
				b, err := r.Call(ctx, "activity", []byte("{}"))
				if err != nil || !json.Valid(b) {
					t.Error(err)
					return
				}
				a.Clear(id)
			}
		})
	}
	wg.Wait()
	if b, err := r.Call(ctx, "activity", []byte("{}")); err != nil || string(b) != "[]" {
		t.Fatal(string(b), err)
	}
}

type panicEnforcer struct{}

func (panicEnforcer) Authorize(context.Context, authz.Subject, string, string) error { panic("failed") }
func TestAuthorizationFailClosed(t *testing.T) {
	_, ctx, _ := fixture(t)
	for _, enforcer := range []authz.Enforcer{nil, (*authz.RBAC)(nil), panicEnforcer{}} {
		r := New(enforcer, audit.SinkFunc(func(context.Context, audit.Entry) error { return nil }))
		if err := Register(r, Method{Name: "op"}, func(context.Context, struct{}) (any, error) { t.Error("called"); return nil, nil }); err != nil {
			t.Fatal(err)
		}
		if len(r.List(ctx)) != 0 {
			t.Error("list")
		}
		if _, err := r.Describe(ctx, "op"); err != ErrDenied {
			t.Error(err)
		}
		if _, err := r.Call(ctx, "op", []byte("{}")); err != ErrDenied {
			t.Error(err)
		}
	}
}
