package mcpauth_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rushteam/beauty/contrib/mcp"
	"github.com/rushteam/beauty/contrib/mcpauth"
	"github.com/rushteam/beauty/pkg/middleware/auth"
)

type emptyIn struct{}

func newAuthn() *auth.StaticTokenAuthenticator {
	a := auth.NewStaticTokenAuthenticator()
	a.AddToken("alice-token", auth.NewUser("alice", "Alice", []string{"admin"}))
	a.AddToken("bob-token", auth.NewUser("bob", "Bob", []string{"viewer"}))
	return a
}

// newServer:whoami 回显 ctx 里的 auth.User;delete 只允许 admin。
func newServer(authz auth.Authorizer, opts ...mcpauth.Option) *mcp.Server {
	s := mcp.NewServer("mcpauth-test", "1.0.0")
	mcp.AddTool(s, &mcp.Tool{Name: "whoami"},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ emptyIn) (*mcp.CallToolResult, any, error) {
			u, ok := auth.GetUserFromContext(ctx)
			if !ok {
				return mcp.Text("anonymous"), nil, nil
			}
			return mcp.Text(u.ID()), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "delete"},
		func(context.Context, *mcp.CallToolRequest, emptyIn) (*mcp.CallToolResult, any, error) {
			return mcp.Text("deleted"), nil, nil
		})
	s.AddReceivingMiddleware(mcpauth.Middleware(authz, opts...))
	return s
}

// connectInMemory 以进程内传输连接(与 stdio 一样不经 HTTP)。
func connectInMemory(t *testing.T, s *mcp.Server) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ct, st := sdk.NewInMemoryTransports()
	go func() { _ = s.Run(ctx, st) }()
	sess, err := mcp.Connect(ctx, "client", ct)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	return sess
}

func newAuthz() *auth.RoleBasedAuthorizer {
	az := auth.NewRoleBasedAuthorizer()
	az.AddPermission("whoami", "tools/call", "admin", "viewer")
	az.AddPermission("delete", "tools/call", "admin")
	return az
}

func newHTTPServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcpauth.RequireAuth(newAuthn(), nil)(mcp.HTTPHandler(newServer(newAuthz()))))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

type bearerRT struct{ token string }

func (b bearerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

func dial(t *testing.T, url, token string) *mcp.ClientSession {
	t.Helper()
	sess, err := mcp.DialHTTP(context.Background(), "client", url,
		mcp.WithHTTPClient(&http.Client{Transport: bearerRT{token: token}}))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	return sess
}

// call 返回工具文本;请求被拒(传输错误或 IsError)时返回 error。
func call(sess *mcp.ClientSession, tool string) (string, error) {
	res, err := sess.CallTool(context.Background(), &sdk.CallToolParams{Name: tool})
	if err != nil {
		return "", err
	}
	if res.IsError {
		return "", errors.New(res.Content[0].(*mcp.TextContent).Text)
	}
	return res.Content[0].(*mcp.TextContent).Text, nil
}

func TestRequireAuth_RejectsInvalidToken(t *testing.T) {
	srv := newHTTPServer(t)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer nope")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
}

func TestMiddleware_UserInContextAndAuthorize(t *testing.T) {
	srv := newHTTPServer(t)

	alice := dial(t, srv.URL+"/mcp", "alice-token")
	if got, err := call(alice, "whoami"); err != nil || got != "alice" {
		t.Fatalf("alice whoami = %q, %v", got, err)
	}
	if got, err := call(alice, "delete"); err != nil || got != "deleted" {
		t.Fatalf("alice delete = %q, %v", got, err)
	}

	bob := dial(t, srv.URL+"/mcp", "bob-token")
	if got, err := call(bob, "whoami"); err != nil || got != "bob" {
		t.Fatalf("bob whoami = %q, %v", got, err)
	}
	if _, err := call(bob, "delete"); err == nil {
		t.Fatal("viewer 调用 delete 应被拒绝")
	}
}

// 无 token 的传输(InMemory/stdio)上:配置了 Authorizer 则 fail-closed,未配置则放行且无用户。
func TestMiddleware_NoUser(t *testing.T) {
	if _, err := call(connectInMemory(t, newServer(newAuthz())), "whoami"); err == nil {
		t.Fatal("配置 Authorizer 但无用户时应拒绝")
	}
	if got, err := call(connectInMemory(t, newServer(nil)), "whoami"); err != nil || got != "anonymous" {
		t.Fatalf("未配置 Authorizer 时 whoami = %q, %v", got, err)
	}
}

func TestWithUser_Stdio(t *testing.T) {
	t.Setenv("MCP_TOKEN", "bob-token")
	bob, err := mcpauth.UserFromEnv(context.Background(), newAuthn(), "MCP_TOKEN")
	if err != nil {
		t.Fatalf("UserFromEnv: %v", err)
	}

	sess := connectInMemory(t, newServer(newAuthz(), mcpauth.WithUser(bob)))
	if got, err := call(sess, "whoami"); err != nil || got != "bob" {
		t.Fatalf("whoami = %q, %v", got, err)
	}
	if _, err := call(sess, "delete"); err == nil {
		t.Fatal("固定用户 bob(viewer)调用 delete 应被拒绝")
	}
}

// 误把 WithUser 配在没有 RequireAuth 的 HTTP 服务上时,HTTP 请求不能冒用固定用户。
func TestWithUser_NotAppliedToHTTP(t *testing.T) {
	alice := auth.NewUser("alice", "Alice", []string{"admin"})
	srv := httptest.NewServer(mcp.HTTPHandler(newServer(newAuthz(), mcpauth.WithUser(alice))))
	t.Cleanup(srv.Close)

	sess, err := mcp.DialHTTP(context.Background(), "client", srv.URL)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	if _, err := call(sess, "whoami"); err == nil {
		t.Fatal("HTTP 请求不应回落到 WithUser 的固定用户")
	}
}

func TestUserFromEnv_Errors(t *testing.T) {
	ctx := context.Background()

	t.Setenv("MCP_TOKEN", "")
	if _, err := mcpauth.UserFromEnv(ctx, newAuthn(), "MCP_TOKEN"); !errors.Is(err, mcpauth.ErrNoToken) {
		t.Fatalf("未设置时应返回 ErrNoToken, got %v", err)
	}

	t.Setenv("MCP_TOKEN", "nope")
	if _, err := mcpauth.UserFromEnv(ctx, newAuthn(), "MCP_TOKEN"); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("无效 token 应包裹 auth.ErrInvalidToken, got %v", err)
	}
}

type failingAuthn struct{ err error }

func (f failingAuthn) Authenticate(context.Context, string) (auth.User, error) { return nil, f.err }

func TestVerifier(t *testing.T) {
	ctx := context.Background()

	ti, err := mcpauth.Verifier(newAuthn())(ctx, "alice-token", nil)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if ti.UserID != "alice" || len(ti.Scopes) != 1 || ti.Scopes[0] != "admin" || ti.Expiration.IsZero() {
		t.Fatalf("TokenInfo = %+v", ti)
	}
	if u, ok := mcpauth.UserFrom(ti); !ok || u.Name() != "Alice" {
		t.Fatalf("UserFrom = %v, %v", u, ok)
	}

	_, err = mcpauth.Verifier(newAuthn())(ctx, "nope", nil)
	if !errors.Is(err, mcp.ErrInvalidToken) || !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("认证失败应同时匹配 mcp.ErrInvalidToken 与 auth.ErrInvalidToken, got %v", err)
	}

	backendDown := errors.New("backend down")
	_, err = mcpauth.Verifier(failingAuthn{backendDown})(ctx, "x", nil)
	if errors.Is(err, mcp.ErrInvalidToken) || !errors.Is(err, backendDown) {
		t.Fatalf("非认证类错误不应映射为 401, got %v", err)
	}

	if _, ok := mcpauth.UserFrom(nil); ok {
		t.Fatal("UserFrom(nil) 应返回 false")
	}
}
