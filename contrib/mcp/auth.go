package mcp

import (
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

// 授权相关类型:MCP server 是 OAuth 2.1 资源服务器,只校验 token;签发 token 的授权服务器由使用方提供。
type (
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
//
// TokenInfo 只能经由本函数进入 SDK:换成其它鉴权中间件时 TokenInfoFrom 返回 nil、
// 会话-用户绑定失效。已有 beauty pkg/middleware/auth 认证器的,用 contrib/mcpauth 适配。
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
