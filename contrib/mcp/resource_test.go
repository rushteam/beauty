package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rushteam/beauty/contrib/mcp"
	"github.com/rushteam/beauty/contrib/mcp/mcptest"
)

func testResource(verify mcp.TokenVerifier) mcp.Resource {
	return mcp.Resource{
		URL:                  "https://api.example.com/mcp",
		AuthorizationServers: []string{"https://auth.example.com"},
		Scopes:               []string{"mcp:access"},
		Verifier:             verify,
	}
}

func staticVerifier(token string, info *mcp.TokenInfo) mcp.TokenVerifier {
	return func(_ context.Context, got string, _ *http.Request) (*mcp.TokenInfo, error) {
		if got != token {
			return nil, mcp.ErrInvalidToken
		}
		return info, nil
	}
}

func TestResourceValidate(t *testing.T) {
	ok := testResource(staticVerifier("x", nil))
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*mcp.Resource){
		"http resource":        func(r *mcp.Resource) { r.URL = "http://api.example.com/mcp" },
		"resource query":       func(r *mcp.Resource) { r.URL = "https://api.example.com/mcp?x=1" },
		"resource fragment":    func(r *mcp.Resource) { r.URL = "https://api.example.com/mcp#x" },
		"resource credentials": func(r *mcp.Resource) { r.URL = "https://u:p@api.example.com/mcp" },
		"no issuer":            func(r *mcp.Resource) { r.AuthorizationServers = nil },
		"http issuer":          func(r *mcp.Resource) { r.AuthorizationServers = []string{"http://auth.example.com"} },
		"scope with space":     func(r *mcp.Resource) { r.Scopes = []string{"mcp access"} },
		"empty scope":          func(r *mcp.Resource) { r.Scopes = []string{""} },
		"no verifier":          func(r *mcp.Resource) { r.Verifier = nil },
	} {
		t.Run(name, func(t *testing.T) {
			r := ok
			mutate(&r)
			if r.Validate() == nil {
				t.Fatal("invalid resource passed validation")
			}
			if r.Mount(http.NewServeMux(), http.NotFoundHandler()) == nil {
				t.Fatal("Mount accepted an invalid resource")
			}
		})
	}
}

func TestResourcePaths(t *testing.T) {
	for url, want := range map[string]string{
		"https://api.example.com/mcp":     "/.well-known/oauth-protected-resource/mcp",
		"https://api.example.com/v1/mcp":  "/.well-known/oauth-protected-resource/v1/mcp",
		"https://api.example.com":         "/.well-known/oauth-protected-resource",
		"https://api.example.com:8443/":   "/.well-known/oauth-protected-resource",
		"https://api.example.com/a%2Fb/x": "/.well-known/oauth-protected-resource/a%2Fb/x",
	} {
		r := mcp.Resource{URL: url}
		if got := r.MetadataPath(); got != want {
			t.Errorf("%s: MetadataPath = %q, want %q", url, got, want)
		}
	}
	r := mcp.Resource{URL: "https://api.example.com:8443/mcp"}
	if got := r.MetadataURL(); got != "https://api.example.com:8443/.well-known/oauth-protected-resource/mcp" {
		t.Fatalf("MetadataURL = %q", got)
	}
}

func TestResourceMountEndToEnd(t *testing.T) {
	verify := func(_ context.Context, token string, _ *http.Request) (*mcp.TokenInfo, error) {
		exp := time.Now().Add(time.Hour)
		switch token {
		case "valid":
			return &mcp.TokenInfo{UserID: "42", Scopes: []string{"mcp:access"}, Expiration: exp}, nil
		case "no-scope":
			return &mcp.TokenInfo{UserID: "42", Expiration: exp}, nil
		}
		return nil, mcp.ErrInvalidToken
	}
	res := testResource(verify)
	srv := mcp.NewServer("resource-test", "1")
	mcp.AddTool(srv, &mcp.Tool{Name: "whoami"}, func(_ context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		return mcp.Text(mcp.TokenInfoFrom(req).UserID), nil, nil
	})
	page := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("guide")) })
	mux := http.NewServeMux()
	if err := res.Mount(mux, mcp.HTTPHandler(srv), mcp.BrowserLanding(page)); err != nil {
		t.Fatal(err)
	}

	for token, want := range map[string]int{"": http.StatusUnauthorized, "bad": http.StatusUnauthorized, "no-scope": http.StatusForbidden} {
		req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != want || !strings.Contains(w.Header().Get("WWW-Authenticate"), res.MetadataURL()) {
			t.Fatalf("token %q: %d %v", token, w.Code, w.Header())
		}
	}

	nav := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	nav.Header.Set("Accept", "text/html")
	nav.Header.Set("Sec-Fetch-Mode", "navigate")
	nav.Header.Set("Sec-Fetch-Dest", "document")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, nav)
	if w.Code != http.StatusOK || w.Body.String() != "guide" {
		t.Fatalf("browser navigation: %d %s", w.Code, w.Body)
	}

	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, res.MetadataPath(), nil))
	var meta mcp.ProtectedResourceMetadata
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &meta) != nil || meta.Resource != res.URL ||
		!slices.Equal(meta.AuthorizationServers, res.AuthorizationServers) || !slices.Equal(meta.ScopesSupported, res.Scopes) {
		t.Fatalf("metadata: %d %s", w.Code, w.Body)
	}

	session := mcptest.Connect(t, mux, mcptest.WithPath("/mcp"), mcptest.WithBearer("valid"))
	got, err := session.CallTool(t.Context(), &sdk.CallToolParams{Name: "whoami"})
	if err != nil {
		t.Fatal(err)
	}
	if text, ok := got.Content[0].(*sdk.TextContent); !ok || text.Text != "42" {
		t.Fatalf("whoami = %+v", got.Content)
	}
}

func TestIsBrowserNavigation(t *testing.T) {
	base := func() *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/mcp", nil)
		r.Header.Set("Accept", "text/html,application/xhtml+xml")
		r.Header.Set("Sec-Fetch-Mode", "navigate")
		r.Header.Set("Sec-Fetch-Dest", "document")
		return r
	}
	if !mcp.IsBrowserNavigation(base()) {
		t.Fatal("address-bar visit not detected")
	}
	for name, mutate := range map[string]func(*http.Request){
		"POST":             func(r *http.Request) { r.Method = http.MethodPost },
		"fetch":            func(r *http.Request) { r.Header.Set("Sec-Fetch-Mode", "cors") },
		"iframe":           func(r *http.Request) { r.Header.Set("Sec-Fetch-Dest", "iframe") },
		"event stream":     func(r *http.Request) { r.Header.Set("Accept", "text/event-stream") },
		"HTML declined":    func(r *http.Request) { r.Header.Set("Accept", "text/html;q=0") },
		"authorization":    func(r *http.Request) { r.Header.Set("Authorization", "Bearer x") },
		"session":          func(r *http.Request) { r.Header.Set("Mcp-Session-Id", "s") },
		"protocol version": func(r *http.Request) { r.Header.Set("MCP-Protocol-Version", "2025-11-25") },
	} {
		r := base()
		mutate(r)
		if mcp.IsBrowserNavigation(r) {
			t.Errorf("%s detected as browser navigation", name)
		}
	}
}

func TestIntrospectionVerifier(t *testing.T) {
	const audience = "https://api.example.com/mcp"
	valid := func() *mcp.Introspection {
		return &mcp.Introspection{
			Active: true, Subject: "42", Scopes: []string{"mcp:access"}, ExpiresAt: time.Now().Add(time.Hour),
			Issuer: "https://auth.example.com", Audience: []string{"other", audience}, Extra: map[string]any{"k": "v"},
		}
	}
	var reported error
	for name, tc := range map[string]struct {
		mutate func(*mcp.Introspection)
		err    error
		want   error
	}{
		"valid":          {},
		"inactive":       {mutate: func(i *mcp.Introspection) { i.Active = false }, want: mcp.ErrInvalidToken},
		"no subject":     {mutate: func(i *mcp.Introspection) { i.Subject = " " }, want: mcp.ErrInvalidToken},
		"expired":        {mutate: func(i *mcp.Introspection) { i.ExpiresAt = time.Now().Add(-time.Second) }, want: mcp.ErrInvalidToken},
		"no expiry":      {mutate: func(i *mcp.Introspection) { i.ExpiresAt = time.Time{} }, want: mcp.ErrInvalidToken},
		"wrong issuer":   {mutate: func(i *mcp.Introspection) { i.Issuer = "https://evil.example.com" }, want: mcp.ErrInvalidToken},
		"wrong audience": {mutate: func(i *mcp.Introspection) { i.Audience = []string{"https://other.example.com"} }, want: mcp.ErrInvalidToken},
		"backend down":   {err: errors.New("redis: connection refused"), want: mcp.ErrIntrospectionUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			reported = nil
			verify := mcp.IntrospectionVerifier(func(ctx context.Context, token string) (*mcp.Introspection, error) {
				if _, ok := ctx.Deadline(); !ok || token != "tok" {
					t.Error("introspection called without deadline or with the wrong token")
				}
				if tc.err != nil {
					return nil, tc.err
				}
				result := valid()
				if tc.mutate != nil {
					tc.mutate(result)
				}
				return result, nil
			}, mcp.IntrospectionOptions{
				Issuer: "https://auth.example.com", Audience: audience,
				OnError: func(_ context.Context, err error) { reported = err },
			})
			info, err := verify(t.Context(), "tok", nil)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if tc.want == nil && (info.UserID != "42" || info.Extra["k"] != "v" || info.Expiration.IsZero()) {
				t.Fatalf("token info = %+v", info)
			}
			if (tc.err != nil) != (reported != nil) || (err != nil && strings.Contains(err.Error(), "redis")) {
				t.Fatalf("backend error handling: reported=%v returned=%v", reported, err)
			}
		})
	}
}

func TestStatelessHTTPHandler(t *testing.T) {
	// 模拟请求带着另一副本签发的会话 ID 落到本进程。
	foreignSession := func(h http.Handler) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Mcp-Session-Id", "issued-by-another-replica")
		req.Header.Set("MCP-Protocol-Version", "2025-06-18")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	if w := foreignSession(mcp.HTTPHandler(buildServer(t))); w.Code != http.StatusNotFound {
		t.Fatalf("stateful handler accepted an unknown session: %d %s", w.Code, w.Body)
	}
	handler := mcp.HTTPHandler(buildServer(t), mcp.WithStateless(), mcp.WithJSONResponse())
	w := foreignSession(handler)
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") ||
		!strings.Contains(w.Body.String(), `"add"`) {
		t.Fatalf("stateless handler rejected a request from another replica's session: %d %v %s", w.Code, w.Header(), w.Body)
	}
	assertAdd(t, mcptest.Connect(t, handler))
}

func TestLoggingMiddleware(t *testing.T) {
	var buf bytes.Buffer
	srv := buildServer(t)
	srv.AddReceivingMiddleware(mcp.LoggingMiddleware(slog.New(slog.NewJSONHandler(&buf, nil))))
	session := mcptest.Connect(t, mcp.HTTPHandler(srv))
	if _, err := session.CallTool(t.Context(), &sdk.CallToolParams{Name: "add", Arguments: map[string]any{"a": 2, "b": 3}}); err != nil {
		t.Fatal(err)
	}
	var found bool
	for line := range strings.Lines(buf.String()) {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatal(err)
		}
		if entry["method"] == "tools/call" {
			found = entry["target"] == "add" && entry["level"] == "INFO" && entry["duration"] != nil
		}
		if strings.Contains(line, `"a"`) {
			t.Fatalf("arguments leaked into the log: %s", line)
		}
	}
	if !found {
		t.Fatalf("missing tools/call log entry: %s", buf.String())
	}
}
