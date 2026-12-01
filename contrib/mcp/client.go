package mcp

import (
	"context"
	"net/http"
	"os/exec"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func newClient(name string) *sdk.Client {
	return sdk.NewClient(&sdk.Implementation{Name: name, Version: "1.0.0"}, nil)
}

type dialConfig struct {
	httpClient   *http.Client
	oauthHandler OAuthHandler
}

// DialOption 配置 DialHTTP。需要 SDK 传输层的其它参数时,自建
// StreamableClientTransport 并用 Connect 连接。
type DialOption func(*dialConfig)

// WithOAuthHandler 让客户端为请求附带 token,并在收到 401/403 时调用 h.Authorize
// 走授权流程后重试。现成实现见 SDK 的 auth.NewAuthorizationCodeHandler(授权码+PKCE)、
// auth/extauth.NewClientCredentialsHandler(机器对机器)等。
func WithOAuthHandler(h OAuthHandler) DialOption {
	return func(c *dialConfig) { c.oauthHandler = h }
}

// WithHTTPClient 指定底层 http.Client(超时、代理、mTLS、自定义 RoundTripper 等)。
func WithHTTPClient(hc *http.Client) DialOption {
	return func(c *dialConfig) { c.httpClient = hc }
}

// DialHTTP 连接一个远程 MCP server(Streamable HTTP)。
func DialHTTP(ctx context.Context, name, endpoint string, opts ...DialOption) (*ClientSession, error) {
	var c dialConfig
	for _, o := range opts {
		o(&c)
	}
	t := &sdk.StreamableClientTransport{
		Endpoint:     endpoint,
		HTTPClient:   c.httpClient,
		OAuthHandler: c.oauthHandler,
	}
	return newClient(name).Connect(ctx, t, nil)
}

// DialCommand 拉起一个子进程 MCP server 并经其 stdio 连接(本地工具)。
func DialCommand(ctx context.Context, name string, cmd *exec.Cmd) (*ClientSession, error) {
	return newClient(name).Connect(ctx, &sdk.CommandTransport{Command: cmd}, nil)
}

// Connect 用任意 Transport 连接(如测试用的 InMemory)。
func Connect(ctx context.Context, name string, t Transport) (*ClientSession, error) {
	return newClient(name).Connect(ctx, t, nil)
}
