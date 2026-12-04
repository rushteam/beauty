// Package mcptest 提供 MCP 端到端测试辅助:用 httptest 承载 http.Handler,
// 经真实的 Streamable HTTP 传输建立客户端会话,可自动附带 Bearer token。
//
//	session := mcptest.Connect(t, handler, mcptest.WithPath("/mcp"), mcptest.WithBearer("valid"))
//	res, err := session.CallTool(ctx, &sdk.CallToolParams{Name: "add"})
package mcptest

import (
	"net/http"
	"net/http/httptest"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type config struct {
	path        string
	token       string
	client      *sdk.Client
	sessionOpts *sdk.ClientSessionOptions
	sse         bool
}

// Option 配置 Connect。
type Option func(*config)

// WithPath 指定端点路径,如 "/mcp";默认连接服务根路径。
func WithPath(path string) Option { return func(c *config) { c.path = path } }

// WithBearer 为每个请求附带 "Authorization: Bearer <token>"。
func WithBearer(token string) Option { return func(c *config) { c.token = token } }

// WithClient 使用自建的 client,如已注册扩展方法的 client;默认新建一个名为 mcptest 的 client。
func WithClient(client *sdk.Client) Option { return func(c *config) { c.client = client } }

// WithSessionOptions 指定 ClientSessionOptions,如固定协商的协议版本。
func WithSessionOptions(opts *sdk.ClientSessionOptions) Option {
	return func(c *config) { c.sessionOpts = opts }
}

// WithStandaloneSSE 建立独立的 SSE 流以接收服务端推送;默认关闭,避免测试结束时等待长连接。
func WithStandaloneSSE() Option { return func(c *config) { c.sse = true } }

// Connect 启动承载 h 的测试服务并建立 MCP 会话,测试结束时自动关闭会话和服务。连接失败时终止测试。
func Connect(t testing.TB, h http.Handler, opts ...Option) *sdk.ClientSession {
	t.Helper()
	c := config{}
	for _, opt := range opts {
		opt(&c)
	}
	if c.client == nil {
		c.client = sdk.NewClient(&sdk.Implementation{Name: "mcptest", Version: "1.0.0"}, nil)
	}
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	httpClient := server.Client()
	if c.token != "" {
		httpClient = &http.Client{Transport: bearer{token: c.token, next: server.Client().Transport}}
	}
	session, err := c.client.Connect(t.Context(), &sdk.StreamableClientTransport{
		Endpoint:             server.URL + c.path,
		HTTPClient:           httpClient,
		DisableStandaloneSSE: !c.sse,
	}, c.sessionOpts)
	if err != nil {
		t.Fatalf("mcptest: connect %s%s: %v", server.URL, c.path, err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

type bearer struct {
	token string
	next  http.RoundTripper
}

func (b bearer) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+b.token)
	return b.next.RoundTrip(req)
}
