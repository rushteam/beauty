// Package mcp 是 beauty 的 Model Context Protocol 集成:把服务能力暴露成 MCP 工具/资源/提示,
// 让 AI 客户端(Claude、IDE、各类 Agent)调用;也能作为 MCP 客户端消费别的 server。
// 作为**独立 Go 模块**发布(github.com/rushteam/beauty/contrib/mcp),薄封装官方
// github.com/modelcontextprotocol/go-sdk——工具入参/出参的 JSON Schema 由 SDK 泛型自动反射生成
// (AddTool[In,Out]),协议/传输/会话都跟随官方演进。不 import beauty 核心。
//
// 文件划分:
//   - mcp.go        基础类型、server 创建与工具注册;
//   - server.go     部署:HTTPHandler(Streamable HTTP,挂 beauty.WithWebServer,可选无状态)、
//     NewStdioService(stdio,结构上满足 beauty.Service);
//   - client.go     客户端:DialHTTP / DialCommand / Connect;
//   - auth.go       授权(MCP Authorization,OAuth 2.1 资源服务器侧)接线;
//   - resource.go   受保护资源:校验配置、推导 RFC 9728 元数据路径、一次挂好端点与元数据;
//   - introspect.go 令牌内省校验器(RFC 7662 语义,内省后端可插拔);
//   - browser.go    浏览器直接打开端点时转给说明页,MCP 客户端请求不受影响;
//   - logging.go    请求日志中间件;
//   - skills/       通过 Skills 扩展(SEP-2640)发布 Skill 目录,同时注册为普通 Resources;
//   - mcptest/      测试辅助:经 httptest 建立带 Bearer token 的 MCP 会话。
//
// 想复用 beauty 核心 pkg/middleware/auth 的 Authenticator/Authorizer(与普通 HTTP 接口
// 同一套用户与权限模型)时,用胶水模块 contrib/mcpauth,本包保持不依赖核心。
//
// 边界(机制而非策略):工具的业务逻辑、token 如何校验(JWT/introspection)、授权服务器、
// 具体 schema 都由使用方定;本包只做"协议 + 注册 + 传输 + 授权接线 + beauty 挂载"。
package mcp

import (
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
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
	ServerOptions   = sdk.ServerOptions
)

// ServerOption 调整 NewServer 使用的 SDK ServerOptions(能力声明、日志、分页等)。
type ServerOption func(*ServerOptions)

// NewServer 创建一个 MCP server(name/version 会在 initialize 握手里报给客户端)。
// 扩展的能力声明须在创建时给出,如 skills.Enable()。
func NewServer(name, version string, opts ...ServerOption) *Server {
	var o *ServerOptions
	if len(opts) > 0 {
		o = &ServerOptions{}
		for _, opt := range opts {
			opt(o)
		}
	}
	return sdk.NewServer(&sdk.Implementation{Name: name, Version: version}, o)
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
