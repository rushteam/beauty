package mcp

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// HTTPOption 配置 HTTPHandler 的 Streamable HTTP 传输。
type HTTPOption func(*sdk.StreamableHTTPOptions)

// WithStateless 启用无状态模式:不校验 Mcp-Session-Id,每个请求用默认初始化参数的临时会话处理。
// 请求不依赖进程内会话,可以落到任意副本,服务多副本部署时无需会话亲和。
// 代价:服务端发起的请求(sampling、elicitation 等)一律失败,独立 SSE 流不可用;
// 依赖客户端初始化参数(协议版本、客户端能力)的功能只能看到默认值。
func WithStateless() HTTPOption {
	return func(o *sdk.StreamableHTTPOptions) { o.Stateless = true }
}

// WithJSONResponse 让响应使用 application/json 而不是 text/event-stream。
func WithJSONResponse() HTTPOption {
	return func(o *sdk.StreamableHTTPOptions) { o.JSONResponse = true }
}

// WithSessionTimeout 关闭空闲超过 d 的会话;默认不关闭。无状态模式下不生效。
func WithSessionTimeout(d time.Duration) HTTPOption {
	return func(o *sdk.StreamableHTTPOptions) { o.SessionTimeout = d }
}

// WithTransportLogger 指定传输层日志;默认不记录。
func WithTransportLogger(l *slog.Logger) HTTPOption {
	return func(o *sdk.StreamableHTTPOptions) { o.Logger = l }
}

// HTTPHandler 返回把 server 以 Streamable HTTP 暴露的 http.Handler,挂到 beauty webserver:
//
//	mux.Handle("/mcp", mcp.HTTPHandler(srv))
//	mux.Handle("/mcp", mcp.HTTPHandler(srv, mcp.WithStateless())) // 多副本部署
//
// 需要授权时外层套 RequireBearerToken(见 auth.go)或用 Resource.Mount(见 resource.go)。
func HTTPHandler(s *Server, opts ...HTTPOption) http.Handler {
	var o *sdk.StreamableHTTPOptions
	if len(opts) > 0 {
		o = &sdk.StreamableHTTPOptions{}
		for _, opt := range opts {
			opt(o)
		}
	}
	return sdk.NewStreamableHTTPHandler(func(*http.Request) *Server { return s }, o)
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
