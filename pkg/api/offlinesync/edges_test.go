package offlinesync_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rushteam/beauty/pkg/api/authz"
	"github.com/rushteam/beauty/pkg/api/offlinesync"
	"github.com/rushteam/beauty/pkg/middleware/idempotencykey"
)

func TestIsolatedOfflineResponses(t *testing.T) {
	h := offlinesync.New(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, _ := authz.SubjectFromContext(r.Context())
		if r.URL.Path == "/text" {
			http.Error(w, "invalid", 400)
			return
		}
		_ = json.NewEncoder(w).Encode(u.ID)
	}))
	defer h.Stop()
	for _, tc := range []struct {
		user, path string
		status     int
		replayed   bool
	}{
		{"a", "/a", 200, false}, {"a", "/a", 200, true}, {"b", "/a", 200, false}, {"b", "/text", 400, false}, {"b", "/bad%zz", 400, false},
	} {
		payload, _ := json.Marshal(offlinesync.Request{Ops: []offlinesync.Op{{ID: "one", Method: "POST", Path: tc.path}}})
		w := httptest.NewRecorder()
		ctx := authz.ContextWithSubject(t.Context(), authz.Subject{ID: tc.user})
		h.ServeHTTP(w, httptest.NewRequestWithContext(ctx, "POST", "/sync", bytes.NewReader(payload)))
		var out offlinesync.Response
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || len(out.Results) != 1 {
			t.Fatalf("invalid batch: %s %v", w.Body, err)
		}
		got := out.Results[0]
		if got.Status != tc.status || got.Replayed != tc.replayed || got.Status == 200 && string(got.Body) != "\""+tc.user+"\"" {
			t.Errorf("unexpected %s", w.Body)
		}
	}
}

func TestIsolatedOfflineNestedMiddleware(t *testing.T) {
	n := 0
	exec := idempotencykey.Middleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Fatal("forwarded credentials")
		}
		n++
		_ = json.NewEncoder(w).Encode(n)
	}))
	h := offlinesync.New(exec)
	defer h.Stop()
	for _, token := range []string{"a", "b", "b"} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/sync", bytes.NewBufferString(`{"ops":[{"id":"one","method":"POST","path":"/a"}]}`))
		r.Header.Set("Authorization", token)
		h.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatal(w.Code)
		}
	}
	if n != 2 {
		t.Fatalf("executions %d, want 2", n)
	}
}
