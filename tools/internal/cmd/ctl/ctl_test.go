package ctl

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestControl(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer token" {
			t.Error("auth")
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /methods/demo", "GET /methods/demo", "GET /methods":
			fmt.Fprint(w, `{"ok":true}`)
		case "GET /events":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, ": ready\n\nevent: changed\ndata: {}\n\ndata: {}\n\n")
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer s.Close()
	for _, tc := range []struct {
		op     string
		args   []string
		follow bool
		lines  int
	}{
		{"call", []string{"demo", "-"}, false, 1}, {"list", nil, false, 1}, {"describe", []string{"demo"}, false, 1}, {"events", nil, false, 1}, {"events", nil, true, 2},
	} {
		var out bytes.Buffer
		if err := run(t.Context(), s.URL, "", "token", tc.op, tc.args, tc.follow, strings.NewReader("{}"), &out); err != nil || strings.Count(out.String(), "\n") != tc.lines {
			t.Fatal(tc, err, out.String())
		}
	}
	for _, url := range []string{"http://example.com", "https://user@example.com", "file:///abc"} {
		if run(t.Context(), url, "", "token", "list", nil, false, nil, nil) == nil {
			t.Fatal(url)
		}
	}
}

func TestEventStreamBoundaries(t *testing.T) {
	for _, tc := range []struct {
		data, want string
		fail       bool
	}{
		{": heartbeat\n\n", "", true},
		{"data: {}\n", "", true},
		{"data: {\"a\":\r\ndata: 1}\r\n\r\n", "{\"a\":1}\n", false},
		{"data: {}\n\n", "{}\n", false},
	} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, tc.data)
		}))
		var out bytes.Buffer
		err := run(t.Context(), s.URL, "", "", "events", nil, false, nil, &out)
		s.Close()
		if (err != nil) != tc.fail || out.String() != tc.want {
			t.Errorf("data=%q output=%q err=%v", tc.data, out.String(), err)
		}
	}
}

func TestRedirectAndInvalidInput(t *testing.T) {
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("followed redirect")
	}))
	defer remote.Close()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			t.Error("invalid request dispatched")
		}
		http.Redirect(w, r, remote.URL, http.StatusTemporaryRedirect)
	}))
	defer s.Close()
	if err := run(t.Context(), s.URL, "", "token", "list", nil, false, nil, io.Discard); err == nil {
		t.Error("unexpected redirect success")
	}
	for _, arg := range []string{"[]", "{}{}", strings.Repeat(" ", 1<<20) + "{}", "\v{}", "{\"a\":\"\xff\"}"} {
		if err := run(t.Context(), s.URL, "", "token", "call", []string{"test", "-"}, false, strings.NewReader(arg), io.Discard); err == nil {
			t.Fatal("invalid input accepted")
		}
	}
}

func TestUnixSocket(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "s")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/control/methods" || r.Header.Get("Authorization") != "Bearer test" {
			t.Error("unexpected request")
		}
		fmt.Fprint(w, "[]")
	})}
	defer srv.Close()
	go func() { _ = srv.Serve(l) }()
	var b bytes.Buffer
	if err := run(t.Context(), "http://local/control", socket, "test", "list", nil, false, nil, &b); err != nil || b.String() != "[]\n" {
		t.Fatal(err, b.String())
	}
}
