package mcp

import (
	"context"
	"net/http"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// HTTPHandler 返回把 server 以 Streamable HTTP 暴露的 http.Handler,挂到 beauty webserver:
//
//	mux.Handle("/mcp", mcp.HTTPHandler(srv))
//
// 需要授权时外层套 RequireBearerToken(见 auth.go)。
func HTTPHandler(s *Server) http.Handler {
	return sdk.NewStreamableHTTPHandler(func(*http.Request) *Server { return s }, nil)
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
