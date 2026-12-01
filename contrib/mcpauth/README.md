# contrib/mcpauth —— 用 beauty 认证/授权保护 MCP 端点(独立模块)

把核心 [`pkg/middleware/auth`](../../pkg/middleware/auth) 的 `Authenticator` / `Authorizer` / `User`
接到 [`contrib/mcp`](../mcp) 的 OAuth 资源服务器授权上。MCP 端点和普通 HTTP 接口于是共用**同一套**
用户与权限模型:同一个认证器、同一套角色规则,工具里和普通 handler 一样用 `auth.GetUserFromContext` 取用户。

这是刻意独立的**胶水模块**:`mcp` 不 import 核心(`pkg/middleware/auth` 会带上 gRPC 等依赖,
不该强加给所有 MCP 使用方),核心也不 import MCP SDK;二者只在这里相遇。

```bash
go get github.com/rushteam/beauty/contrib/mcpauth@latest
```

## 用法

```go
import (
    "github.com/rushteam/beauty/contrib/mcp"
    "github.com/rushteam/beauty/contrib/mcpauth"
    "github.com/rushteam/beauty/pkg/middleware/auth"
)

// 1) 认证器、授权器直接复用普通 HTTP 接口那一套
authn := auth.NewSimpleJWTAuthenticator(secret) // 或 Static / Callback / Chain …
authz := auth.NewRoleBasedAuthorizer()
authz.AddPermission("get_price", "tools/call", "viewer", "admin") // 资源=工具名,动作=MCP 方法
authz.AddPermission("place_order", "tools/call", "admin")

// 2) server 装接收中间件:注入用户 + 逐调用授权(authz 可为 nil,只注入用户)
srv := mcp.NewServer("exchange", "1.0.0")
srv.AddReceivingMiddleware(mcpauth.Middleware(authz))

// 3) HTTP 层用同一个认证器校验 Bearer token(401/403 + WWW-Authenticate 照常)
mux.Handle(mcp.ProtectedResourceMetadataPath, mcp.ProtectedResourceMetadataHandler(meta))
mux.Handle("/mcp", mcpauth.RequireAuth(authn, &mcp.BearerTokenOptions{
    ResourceMetadataURL: base + mcp.ProtectedResourceMetadataPath,
})(mcp.HTTPHandler(srv)))

// 4) 工具里取用户,与普通 HTTP handler 写法一致
mcp.AddTool(srv, &mcp.Tool{Name: "place_order"},
    func(ctx context.Context, req *mcp.CallToolRequest, in OrderIn) (*mcp.CallToolResult, any, error) {
        u, _ := auth.GetUserFromContext(ctx)
        return mcp.Text("ok by " + u.ID()), nil, nil
    })
```

## stdio 场景(可选)

stdio 请求不经 HTTP,没有 Bearer token。需要区分用户时,启动时用同一个认证器校验环境变量里的 token,
把用户固定注入:

```go
u, err := mcpauth.UserFromEnv(ctx, authn, "EXCHANGE_TOKEN") // 未设置返回 ErrNoToken
if err != nil {
    log.Fatal(err)
}
srv.AddReceivingMiddleware(mcpauth.Middleware(authz, mcpauth.WithUser(u)))
app := beauty.New(beauty.WithService(mcp.NewStdioService(srv, "exchange")))
```

不配置 `WithUser` 时行为不变。`WithUser` 只作用于非 HTTP 请求,误配在 HTTP 服务上也不会让未认证请求冒用该身份。
token 只在启动时校验一次。可选登录、CLI 预登录等写法见 [docs/mcp-auth.md](../../docs/mcp-auth.md)。

## 映射规则

| beauty | MCP |
|---|---|
| `Authenticator.Authenticate` 成功 | `TokenInfo{UserID: User.ID(), Scopes: User.Roles()}`,User 随之带入 SDK |
| `auth.IsAuthError(err)` 为真 | 401(包裹 `mcp.ErrInvalidToken`,原错误仍可 `errors.Is`) |
| 其它错误(如认证后端不可用) | 500 |
| `BearerTokenOptions.Scopes` | 需**全部**具备的角色,缺任一 → 403 |
| `Authorizer.Authorize(ctx, user, 资源, 动作)` | `tools/call`→工具名、`resources/read`→URI、`prompts/get`→提示名;动作为方法名 |

- 配了 `Authorizer` 但请求没有用户(未经 `RequireAuth`,也未配置 `WithUser`)时一律拒绝(fail-closed)。
- 列举类方法(`tools/list` 等)不做过滤。
- 未装 `Middleware` 时,也可在工具里用 `mcpauth.UserFrom(mcp.TokenInfoFrom(req))` 取用户。
- `auth.User` 不带过期时间(过期由认证器校验),`TokenInfo.Expiration` 填为当前请求的短有效期。

## 边界

用哪个认证器、角色与权限规则、授权服务器都是 policy;本包只做"beauty 认证/授权模型 ↔ MCP 授权"的适配。
