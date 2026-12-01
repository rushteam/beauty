package mcp_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/oauth2"

	"github.com/rushteam/beauty/contrib/mcp"
)

const testScope = "mcp:tools"

// verifyToken:good → alice 且带 scope;noscope → bob 无 scope;其余视为无效。
func verifyToken(_ context.Context, token string, _ *http.Request) (*mcp.TokenInfo, error) {
	exp := time.Now().Add(time.Hour)
	switch token {
	case "good":
		return &mcp.TokenInfo{UserID: "alice", Scopes: []string{testScope}, Expiration: exp}, nil
	case "noscope":
		return &mcp.TokenInfo{UserID: "bob", Expiration: exp}, nil
	}
	return nil, fmt.Errorf("%w: unknown token", mcp.ErrInvalidToken)
}

type whoamiIn struct{}

// newAuthServer 起一个受保护的 MCP 端点 + 元数据端点,whoami 工具回显调用者 UserID。
func newAuthServer(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	s := mcp.NewServer("auth-server", "1.0.0")
	mcp.AddTool(s, &mcp.Tool{Name: "whoami", Description: "返回调用者"},
		func(_ context.Context, req *mcp.CallToolRequest, _ whoamiIn) (*mcp.CallToolResult, any, error) {
			ti := mcp.TokenInfoFrom(req)
			if ti == nil {
				return nil, nil, errors.New("no token info")
			}
			return mcp.Text(ti.UserID), nil, nil
		})

	mux := http.NewServeMux()
	httpSrv := httptest.NewServer(mux)
	t.Cleanup(httpSrv.Close)

	metaURL := httpSrv.URL + mcp.ProtectedResourceMetadataPath
	mux.Handle(mcp.ProtectedResourceMetadataPath, mcp.ProtectedResourceMetadataHandler(&mcp.ProtectedResourceMetadata{
		Resource:             httpSrv.URL + "/mcp",
		AuthorizationServers: []string{"https://auth.example.com"},
		ScopesSupported:      []string{testScope},
	}))
	mux.Handle("/mcp", mcp.RequireBearerToken(verifyToken, &mcp.BearerTokenOptions{
		ResourceMetadataURL: metaURL,
		Scopes:              []string{testScope},
	})(mcp.HTTPHandler(s)))
	return httpSrv, metaURL
}

func postMCP(t *testing.T, url, token string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()
	return resp
}

func callWhoami(t *testing.T, sess *mcp.ClientSession) string {
	t.Helper()
	res, err := sess.CallTool(context.Background(), &sdk.CallToolParams{Name: "whoami"})
	if err != nil {
		t.Fatalf("call whoami: %v", err)
	}
	if res.IsError || len(res.Content) == 0 {
		t.Fatalf("whoami 失败: %+v", res)
	}
	return res.Content[0].(*mcp.TextContent).Text
}

func TestAuth_RejectsMissingAndInvalidToken(t *testing.T) {
	srv, metaURL := newAuthServer(t)

	for _, token := range []string{"", "bad"} {
		resp := postMCP(t, srv.URL+"/mcp", token)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("token=%q status = %d, want 401", token, resp.StatusCode)
		}
		if h := resp.Header.Get("WWW-Authenticate"); !strings.Contains(h, `resource_metadata="`+metaURL+`"`) {
			t.Fatalf("WWW-Authenticate = %q, 应含 resource_metadata", h)
		}
	}

	if _, err := mcp.DialHTTP(context.Background(), "client", srv.URL+"/mcp"); err == nil {
		t.Fatal("未带 token 的 DialHTTP 应失败")
	}
}

func TestAuth_InsufficientScope(t *testing.T) {
	srv, _ := newAuthServer(t)
	if resp := postMCP(t, srv.URL+"/mcp", "noscope"); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", resp.StatusCode)
	}
}

func TestAuth_ProtectedResourceMetadata(t *testing.T) {
	srv, metaURL := newAuthServer(t)
	resp, err := http.Get(metaURL)
	if err != nil {
		t.Fatalf("get metadata: %v", err)
	}
	defer resp.Body.Close()
	var m mcp.ProtectedResourceMetadata
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if m.Resource != srv.URL+"/mcp" || len(m.AuthorizationServers) != 1 {
		t.Fatalf("metadata = %+v", m)
	}
}

// fakeOAuth 模拟授权流程:初始无 token,收到 401 后"授权"拿到 good,由传输层重试。
type fakeOAuth struct {
	mu        sync.Mutex
	token     string
	calls     int
	challenge string
}

func (f *fakeOAuth) TokenSource(context.Context) (oauth2.TokenSource, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.token == "" {
		return nil, nil
	}
	return oauth2.StaticTokenSource(&oauth2.Token{AccessToken: f.token}), nil
}

func (f *fakeOAuth) Authorize(_ context.Context, _ *http.Request, resp *http.Response) error {
	resp.Body.Close()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.challenge = resp.Header.Get("WWW-Authenticate")
	f.token = "good"
	return nil
}

func TestAuth_ClientOAuthHandler(t *testing.T) {
	srv, metaURL := newAuthServer(t)
	h := &fakeOAuth{}

	sess, err := mcp.DialHTTP(context.Background(), "client", srv.URL+"/mcp", mcp.WithOAuthHandler(h))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer sess.Close()

	if got := callWhoami(t, sess); got != "alice" {
		t.Fatalf("whoami = %q, want alice", got)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.calls != 1 {
		t.Fatalf("Authorize 调用次数 = %d, want 1", h.calls)
	}
	if !strings.Contains(h.challenge, metaURL) {
		t.Fatalf("Authorize 收到的 challenge = %q, 应含元数据地址", h.challenge)
	}
}

type bearerRT struct{ token string }

func (b bearerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

func TestAuth_ClientHTTPClient(t *testing.T) {
	srv, _ := newAuthServer(t)
	hc := &http.Client{Transport: bearerRT{token: "good"}}

	sess, err := mcp.DialHTTP(context.Background(), "client", srv.URL+"/mcp", mcp.WithHTTPClient(hc))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer sess.Close()
	if got := callWhoami(t, sess); got != "alice" {
		t.Fatalf("whoami = %q, want alice", got)
	}
}

func TestTokenInfoFrom_Nil(t *testing.T) {
	if mcp.TokenInfoFrom(nil) != nil || mcp.TokenInfoFrom(&mcp.CallToolRequest{}) != nil {
		t.Fatal("无授权信息时应返回 nil")
	}
}
