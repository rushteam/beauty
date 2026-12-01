// Package mcp 是 beauty 的 Model Context Protocol 集成:把服务能力暴露成 MCP 工具/资源/提示,
// 让 AI 客户端(Claude、IDE、各类 Agent)调用;也能作为 MCP 客户端消费别的 server。
// 作为**独立 Go 模块**发布(github.com/rushteam/beauty/contrib/mcp),薄封装官方
// github.com/modelcontextprotocol/go-sdk——工具入参/出参的 JSON Schema 由 SDK 泛型自动反射生成
// (AddTool[In,Out]),协议/传输/会话都跟随官方演进。不 import beauty 核心。
//
// 两种部署:
//   - 远程:HTTPHandler(server) 是 http.Handler(Streamable HTTP),挂到 beauty.WithWebServer;
//   - 本地工具:NewStdioService(server) 结构上满足 beauty.Service,或 server.Run(ctx, &StdioTransport{})。
//
// 客户端:DialHTTP / DialCommand / Connect 得到会话,ListTools/CallTool 调用。
//
// 授权(MCP Authorization,OAuth 2.1 资源服务器侧):
//   - 服务端:RequireBearerToken(verifier, opts)(HTTPHandler(srv)) 校验 Bearer token,
//     ProtectedResourceMetadataHandler 暴露 RFC 9728 元数据供客户端发现授权服务器;
//     工具里用 TokenInfoFrom(req) 取调用者身份/scope 做细粒度授权。
//   - 客户端:DialHTTP(ctx, name, endpoint, WithOAuthHandler(h)) 在 401/403 时走授权流程并重试。
//
// 边界(机制而非策略):工具的业务逻辑、token 如何校验(JWT/introspection)、授权服务器、
// 具体 schema 都由使用方定;本包只做"协议 + 注册 + 传输 + 授权接线 + beauty 挂载"。
package mcp

import (
	"context"
	"net/http"
	"os/exec"

	"github.com/modelcontextprotocol/go-sdk/auth"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

// 复用 SDK 类型,让使用方只 import 本包即可拿到常用类型。
type (
	Server          = sdk.Server
	Tool            = sdk.Tool
	CallToolRequest = sdk.CallToolRequest
	CallToolResult  = sdk.CallToolResult
	Content         = sdk.Content
	TextContent     = sdk.TextContent
	ClientSession   = sdk.ClientSession
	Transport       = sdk.Transport

	TokenInfo                 = auth.TokenInfo
	TokenVerifier             = auth.TokenVerifier
	BearerTokenOptions        = auth.RequireBearerTokenOptions
	ProtectedResourceMetadata = oauthex.ProtectedResourceMetadata
	OAuthHandler              = auth.OAuthHandler
)

// TokenVerifier 校验失败时应返回包裹了 ErrInvalidToken 的错误(→ 401);
// 包裹 ErrOAuth 则返回 400,其余错误返回 500。
var (
	ErrInvalidToken = auth.ErrInvalidToken
	ErrOAuth        = auth.ErrOAuth
)

// ProtectedResourceMetadataPath 是 RFC 9728 规定的受保护资源元数据 well-known 路径。
const ProtectedResourceMetadataPath = "/.well-known/oauth-protected-resource"

// NewServer 创建一个 MCP server(name/version 会在 initialize 握手里报给客户端)。
func NewServer(name, version string) *Server {
	return sdk.NewServer(&sdk.Implementation{Name: name, Version: version}, nil)
}

// AddTool 注册一个类型安全的工具:In/Out 是 Go 结构体,SDK 自动按其字段(json/jsonschema 标签)
// 反射生成入参/出参 JSON Schema 并做校验。handler 返回文本结果用 Text(...),或返回结构化 Out
// 让 SDK 生成 structured content。
func AddTool[In, Out any](s *Server, t *Tool, handler sdk.ToolHandlerFor[In, Out]) {
	sdk.AddTool(s, t, handler)
}

// Text 构造一个纯文本工具结果。
func Text(s string) *CallToolResult {
	return &CallToolResult{Content: []Content{&TextContent{Text: s}}}
}

// HTTPHandler 返回把 server 以 Streamable HTTP 暴露的 http.Handler,挂到 beauty webserver:
//
//	mux.Handle("/mcp", mcp.HTTPHandler(srv))  // 鉴权由外层中间件负责(policy)
func HTTPHandler(s *Server) http.Handler {
	return sdk.NewStreamableHTTPHandler(func(*http.Request) *Server { return s }, nil)
}

// RequireBearerToken 返回校验 Bearer token 的 HTTP 中间件,套在 HTTPHandler 外层:
//
//	mux.Handle("/mcp", mcp.RequireBearerToken(verify, &mcp.BearerTokenOptions{
//	    ResourceMetadataURL: "https://host" + mcp.ProtectedResourceMetadataPath,
//	    Scopes:              []string{"mcp:tools"},
//	})(mcp.HTTPHandler(srv)))
//
// 失败返回 401/403 并带 WWW-Authenticate(含 resource_metadata,供客户端发现授权服务器);
// 成功则把 TokenInfo 放进请求 context,SDK 会将其透传到工具的 req.Extra.TokenInfo,
// 并在 TokenInfo.UserID 非空时把会话绑定到该用户,防止会话劫持。
// 注意:verifier 返回的 TokenInfo.Expiration 必须非零,否则一律 401。
// 用其它鉴权中间件替代本函数时 TokenInfo 不会进入 context,TokenInfoFrom 将返回 nil。
func RequireBearerToken(verifier TokenVerifier, opts *BearerTokenOptions) func(http.Handler) http.Handler {
	return auth.RequireBearerToken(verifier, opts)
}

// ProtectedResourceMetadataHandler 返回 RFC 9728 受保护资源元数据端点(允许任意来源 CORS),
// 通常挂在 ProtectedResourceMetadataPath。
func ProtectedResourceMetadataHandler(m *ProtectedResourceMetadata) http.Handler {
	return auth.ProtectedResourceMetadataHandler(m)
}

// TokenInfoFrom 取出本次工具调用的 Bearer token 信息;未经 RequireBearerToken
// (如 stdio、InMemory 传输或未启用授权)时返回 nil。
func TokenInfoFrom(req *CallToolRequest) *TokenInfo {
	if req == nil || req.Extra == nil {
		return nil
	}
	return req.Extra.TokenInfo
}

// Service 以 stdio 运行 MCP server,结构上满足 beauty.Service(Start/String),可
// beauty.WithService(mcp.NewStdioService(srv, "x")) 挂进框架、随 app 停机。
type Service struct {
	s    *Server
	name string
}

// NewStdioService 把 server 包成 stdio 传输的 Service(本地工具场景,如被 Claude Desktop 拉起)。
func NewStdioService(s *Server, name string) *Service {
	if name == "" {
		name = "mcp"
	}
	return &Service{s: s, name: name}
}

// Start 运行 server 直到 ctx 取消——满足 beauty.Service。
func (svc *Service) Start(ctx context.Context) error { return svc.s.Run(ctx, &sdk.StdioTransport{}) }

// String 满足 beauty.Service。
func (svc *Service) String() string { return "mcp.Service(" + svc.name + "@stdio)" }

// ===== 客户端 =====

func newClient(name string) *sdk.Client {
	return sdk.NewClient(&sdk.Implementation{Name: name, Version: "1.0.0"}, nil)
}

// DialOption 配置 DialHTTP 使用的 Streamable HTTP 客户端传输。
type DialOption func(*sdk.StreamableClientTransport)

// WithOAuthHandler 让客户端为请求附带 token,并在收到 401/403 时调用 h.Authorize
// 走授权流程后重试。现成实现见 SDK 的 auth.NewAuthorizationCodeHandler(授权码+PKCE)、
// auth/extauth.NewClientCredentialsHandler(机器对机器)等。
func WithOAuthHandler(h OAuthHandler) DialOption {
	return func(t *sdk.StreamableClientTransport) { t.OAuthHandler = h }
}

// WithHTTPClient 指定底层 http.Client(超时、代理、mTLS、自定义 RoundTripper 等)。
func WithHTTPClient(c *http.Client) DialOption {
	return func(t *sdk.StreamableClientTransport) { t.HTTPClient = c }
}

// DialHTTP 连接一个远程 MCP server(Streamable HTTP)。
func DialHTTP(ctx context.Context, name, endpoint string, opts ...DialOption) (*ClientSession, error) {
	t := &sdk.StreamableClientTransport{Endpoint: endpoint}
	for _, o := range opts {
		o(t)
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
