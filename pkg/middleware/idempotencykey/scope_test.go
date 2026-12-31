package idempotencykey

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"

	"github.com/rushteam/beauty/pkg/api/authz"
	"github.com/rushteam/beauty/pkg/store/idempotency"
)

func TestResponseScope(t *testing.T) {
	n := 0
	h := Middleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		fmt.Fprint(w, n)
	}))
	for _, tc := range []struct{ user, method, path, token, want string }{
		{"a", "POST", "/a", "", "1"}, {"a", "POST", "/a", "", "1"}, {"b", "POST", "/a", "", "2"},
		{"b", "POST", "/b", "", "3"}, {"b", "PUT", "/b", "", "4"}, {"", "POST", "/a", "Bearer one", "5"}, {"", "POST", "/a", "Bearer two", "6"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		if tc.user != "" {
			req = req.WithContext(authz.ContextWithSubject(req.Context(), authz.Subject{ID: tc.user}))
		}
		req.Header.Set(Header, "same")
		req.Header.Set("Authorization", tc.token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Body.String() != tc.want {
			t.Errorf("got %s, want %s", w.Body, tc.want)
		}
	}
}

func TestAbortedResponseIsNotReplayed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		unblock := make(chan struct{})
		store := idempotency.New[cached]()
		defer store.Stop()
		h := wrap(config{methods: map[string]bool{"POST": true}}, store, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-unblock; panic("boom") }))
		call := func() (code int) {
			defer func() {
				if recover() != nil {
					code = -1
				}
			}()
			r := httptest.NewRequestWithContext(context.Background(), "POST", "/", nil)
			r.Header.Set(Header, "k")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			return w.Code
		}
		owner, waiter := make(chan int, 1), make(chan int, 1)
		go func() { owner <- call() }()
		synctest.Wait()
		go func() { waiter <- call() }()
		synctest.Wait()
		close(unblock)
		if first, second := <-owner, <-waiter; first != -1 || second != 503 {
			t.Errorf("codes %d, %d", first, second)
		}
	})
}

func TestResponseScopeAndStatus(t *testing.T) {
	factory := Middleware(WithScope(func(r *http.Request) string { return r.Header.Get("Tenant") }))
	count := 0
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count++
		fmt.Fprint(w, count)
		w.WriteHeader(http.StatusInternalServerError) // 写出正文后设置的状态应忽略。
	})
	a, b := factory(next), factory(next)
	for _, tc := range []struct {
		h                        http.Handler
		host, tenant, path, want string
	}{
		{a, "a", "one", "/x", "1"}, {a, "a", "one", "/x", "1"}, {a, "a", "two", "/x", "2"},
		{a, "b", "two", "/x", "3"}, {a, "b", "two", "/x?t=1", "4"}, {b, "b", "two", "/x?t=1", "5"},
	} {
		req := httptest.NewRequest("POST", tc.path, nil)
		req.Host = tc.host
		req.Header.Set("Tenant", tc.tenant)
		req.Header.Set(Header, "same")
		w := httptest.NewRecorder()
		tc.h.ServeHTTP(w, req)
		if w.Code != 200 || w.Body.String() != tc.want {
			t.Errorf("got %d %q, want 200 %s", w.Code, w.Body.String(), tc.want)
		}
	}
}
