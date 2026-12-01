// Package mcpauth 把 beauty 核心的 pkg/middleware/auth(Authenticator / Authorizer / User)
// 接到 contrib/mcp 的 OAuth 资源服务器授权上,让 MCP 端点与普通 HTTP 接口共用同一套
// 用户与权限模型:
//
//   - RequireAuth / Verifier:把 auth.Authenticator 适配成 mcp.TokenVerifier,经
//     mcp.RequireBearerToken 做 HTTP 层校验(401/403 + WWW-Authenticate 照常生效);
//   - Middleware:SDK 接收中间件,把认证出的 auth.User 注入 handler ctx——工具里用
//     auth.GetUserFromContext(ctx) 取用户,与普通 HTTP handler 写法一致;可选用
//     auth.Authorizer 对 tools/call、resources/read、prompts/get 逐个授权;
//   - UserFromEnv + WithUser(可选):stdio 场景启动时用同一个 Authenticator 校验环境变量里的
//     token,把得到的用户固定注入 stdio 请求。
//
// 刻意独立的胶水模块:contrib/mcp 不 import 核心(避免把 gRPC 等依赖带给所有 MCP 使用方),
// 核心不 import MCP SDK;二者只在这里相遇。
package mcpauth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rushteam/beauty/contrib/mcp"
	"github.com/rushteam/beauty/pkg/middleware/auth"
)

const userKey = "beauty.auth.user"

// auth.User 不带过期时间(过期已由 Authenticator 校验),而 SDK 要求 Expiration 非零;
// 校验逐请求进行,给一个覆盖本次请求的短有效期即可。
const requestValidity = time.Minute

// RequireAuth 用 beauty 认证器保护 MCP 端点,等价于 mcp.RequireBearerToken(Verifier(authn), opts):
//
//	mux.Handle("/mcp", mcpauth.RequireAuth(authn, &mcp.BearerTokenOptions{
//	    ResourceMetadataURL: base + mcp.ProtectedResourceMetadataPath,
//	})(mcp.HTTPHandler(srv)))
//
// opts.Scopes 对应 User.Roles(),须全部具备,否则 403。
func RequireAuth(authn auth.Authenticator, opts *mcp.BearerTokenOptions) func(http.Handler) http.Handler {
	return mcp.RequireBearerToken(Verifier(authn), opts)
}

// Verifier 把 auth.Authenticator 适配成 mcp.TokenVerifier:
// UserID ← User.ID(),Scopes ← User.Roles(),User 本身随 TokenInfo 带入 SDK 供 Middleware 取用。
// 认证类错误(auth.IsAuthError)映射为 401,其它错误(如认证后端不可用)返回 500。
func Verifier(authn auth.Authenticator) mcp.TokenVerifier {
	return func(ctx context.Context, token string, _ *http.Request) (*mcp.TokenInfo, error) {
		u, err := authn.Authenticate(ctx, token)
		if err != nil {
			if auth.IsAuthError(err) {
				return nil, fmt.Errorf("%w: %w", mcp.ErrInvalidToken, err)
			}
			return nil, err
		}
		if u == nil {
			return nil, mcp.ErrInvalidToken
		}
		return &mcp.TokenInfo{
			UserID:     u.ID(),
			Scopes:     u.Roles(),
			Expiration: time.Now().Add(requestValidity),
			Extra:      map[string]any{userKey: u},
		}, nil
	}
}

// UserFrom 取出 Verifier 认证出的 auth.User;未经 RequireAuth/Verifier 时返回 false。
func UserFrom(ti *mcp.TokenInfo) (auth.User, bool) {
	if ti == nil {
		return nil, false
	}
	u, ok := ti.Extra[userKey].(auth.User)
	return u, ok
}

// ErrNoToken 表示 UserFromEnv 读取的环境变量未设置。
var ErrNoToken = errors.New("mcpauth: token not provided")

// UserFromEnv 用 authn 校验环境变量 key 中的 token,供 stdio 服务启动时调用,
// 结果交给 WithUser。变量未设置返回 ErrNoToken,校验失败返回包裹了认证器原错误的 error。
// token 只在启动时校验一次,进程存活期间不会因 token 过期或吊销而失效。
func UserFromEnv(ctx context.Context, authn auth.Authenticator, key string) (auth.User, error) {
	token := os.Getenv(key)
	if token == "" {
		return nil, fmt.Errorf("%w: $%s", ErrNoToken, key)
	}
	u, err := authn.Authenticate(ctx, token)
	if err != nil {
		return nil, fmt.Errorf("mcpauth: authenticate $%s: %w", key, err)
	}
	if u == nil {
		return nil, fmt.Errorf("mcpauth: authenticate $%s: %w", key, auth.ErrInvalidToken)
	}
	return u, nil
}

type options struct {
	user auth.User
}

// Option 配置 Middleware。
type Option func(*options)

// WithUser 为不经 HTTP 的请求(stdio、InMemory)指定固定用户,通常取自 UserFromEnv。
// 经 Streamable HTTP 到达的请求只认 RequireAuth 认证出的用户,不会回落到这里,
// 因此误配在 HTTP 服务上也不会让未认证请求冒用该身份。
func WithUser(u auth.User) Option {
	return func(o *options) { o.user = u }
}

// Middleware 返回 SDK 接收中间件,装到 server 上:
//
//	srv.AddReceivingMiddleware(mcpauth.Middleware(authz)) // authz 可为 nil
//
// 有用户时以 auth.WithUser 注入 handler ctx。authz 非 nil 时,对 tools/call(资源=工具名)、
// resources/read(资源=URI)、prompts/get(资源=提示名)调用 authz.Authorize(ctx, user, 资源, 方法名),
// 拒绝则该请求返回错误;无用户(未经 RequireAuth 且未配置 WithUser)时一律拒绝(fail-closed)。
// 列举类方法(tools/list 等)不做过滤。
func Middleware(authz auth.Authorizer, opts ...Option) sdk.Middleware {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	return func(next sdk.MethodHandler) sdk.MethodHandler {
		return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
			u := userOf(req, o.user)
			if u != nil {
				ctx = auth.WithUser(ctx, u)
			}
			if authz != nil {
				if resource, ok := resourceOf(req); ok {
					if u == nil {
						return nil, fmt.Errorf("mcpauth: %s %q: %w", method, resource, auth.ErrUnauthorized)
					}
					if err := authz.Authorize(ctx, u, resource, method); err != nil {
						return nil, fmt.Errorf("mcpauth: %s %q: %w", method, resource, err)
					}
				}
			}
			return next(ctx, method, req)
		}
	}
}

// userOf 优先取 HTTP 层认证出的用户;只有非 HTTP 请求(无 Header)才回落到固定用户。
func userOf(req sdk.Request, fixed auth.User) auth.User {
	extra := req.GetExtra()
	if extra != nil {
		if u, ok := UserFrom(extra.TokenInfo); ok {
			return u
		}
		if extra.Header != nil {
			return nil
		}
	}
	return fixed
}

func resourceOf(req sdk.Request) (string, bool) {
	switch p := req.GetParams().(type) {
	case *sdk.CallToolParamsRaw:
		return p.Name, true
	case *sdk.ReadResourceParams:
		return p.URI, true
	case *sdk.GetPromptParams:
		return p.Name, true
	}
	return "", false
}
