# MCP 身份认证与授权

给 MCP Server 加登录,方案取决于部署方式:**远程(Streamable HTTP)** 走 OAuth 2.1 / Bearer token,
**本地(stdio)** 走环境变量等本地凭证。本文说明各场景怎么选、Beauty 负责哪一层、代码怎么写。

相关模块:[`contrib/mcp`](../contrib/mcp)(协议与授权接线,不依赖核心)、
[`contrib/mcpauth`](../contrib/mcpauth)(胶水:复用核心 [`pkg/middleware/auth`](../pkg/middleware/auth) 的认证/授权)。

## 选型

| 方案 | 部署 | 用户体验 | Beauty 支持 |
|---|---|---|---|
| OAuth 2.1 + PKCE | 远程 | 客户端弹浏览器一键授权,自动续期 | `mcp.RequireBearerToken` + 元数据端点;客户端 `mcp.WithOAuthHandler` |
| Bearer token / API Key | 远程 | 用户从 Web 后台复制一次密钥 | `mcpauth.RequireAuth` 复用现有认证器,或自写 `mcp.TokenVerifier` |
| 环境变量 | stdio | 在客户端配置文件 `env` 里填 token | `mcpauth.UserFromEnv` + `mcpauth.WithUser`(**可选**) |
| 本地 CLI 预登录 | stdio | 首次跑 `login` 命令,之后无感 | 登录流程由应用实现;启动时读凭证后同样交给 `mcpauth.WithUser` |

stdio 登录是**可选项**:本地工具由客户端以子进程拉起,天然只服务本机一个用户,很多场景不需要登录。
需要区分用户身份、按角色限制工具(例如同一个工具要连用户自己的账号)时再开启。

> 远程传输只支持 **Streamable HTTP**。旧的 HTTP+SSE 传输自 2025-03-26 版规范起已被取代。

## 分层:谁负责什么

```
MCP Client ──(1) 401 + WWW-Authenticate──▶ 发现元数据 ──▶ 授权服务器(IdP)登录/签发 token
     │                                                          │
     └──(2) Authorization: Bearer <token> ──▶ MCP Server(资源服务器)校验 token ──▶ 工具
```

| 角色 | 由谁提供 |
|---|---|
| 授权服务器:登录页、签发 token、客户端注册(Client ID Metadata Document / DCR) | 外部 IdP:Keycloak、Auth0、Casdoor、Okta、Azure AD,或自建 |
| 资源服务器:校验 token、返回 401/403 与元数据、把身份交给工具 | **Beauty**(`contrib/mcp` / `contrib/mcpauth`) |
| 客户端:发现、授权、带 token 重试 | MCP 客户端(Claude、Cursor…),或 `mcp.DialHTTP(..., mcp.WithOAuthHandler(h))` |

Beauty 不内置授权服务器。客户端注册方式由 IdP 决定,较新规范(2025-11-25)优先推荐
Client ID Metadata Document,DCR 为可选;SDK 客户端两种都支持。

## 远程:OAuth 2.1

```go
base := "https://api.example.com"

verify := func(ctx context.Context, token string, r *http.Request) (*mcp.TokenInfo, error) {
    claims, err := verifyIdPJWT(token) // 用 IdP 的 JWKS 验签,或调 introspection
    if err != nil {
        return nil, fmt.Errorf("%w: %v", mcp.ErrInvalidToken, err) // → 401
    }
    return &mcp.TokenInfo{UserID: claims.Sub, Scopes: claims.Scopes, Expiration: claims.Exp}, nil
}

mux.Handle(mcp.ProtectedResourceMetadataPath, mcp.ProtectedResourceMetadataHandler(&mcp.ProtectedResourceMetadata{
    Resource:             base + "/mcp",
    AuthorizationServers: []string{"https://auth.example.com"},
    ScopesSupported:      []string{"mcp:tools"},
}))
mux.Handle("/mcp", mcp.RequireBearerToken(verify, &mcp.BearerTokenOptions{
    ResourceMetadataURL: base + mcp.ProtectedResourceMetadataPath,
    Scopes:              []string{"mcp:tools"},
})(mcp.HTTPHandler(srv)))
```

工具里用 `mcp.TokenInfoFrom(req)` 取 `UserID` / `Scopes`。

## 远程:API Key,或复用已有的 Beauty 认证

已经用 `pkg/middleware/auth` 保护普通 HTTP 接口时,MCP 端点直接复用同一套:

```go
authn := auth.NewStaticTokenAuthenticator() // 或 SimpleJWT / Callback / Chain / 自己的实现
authn.AddToken("sk-alice", auth.NewUser("alice", "Alice", []string{"admin"}))

authz := auth.NewRoleBasedAuthorizer()
authz.AddPermission("place_order", "tools/call", "admin") // 资源=工具名,动作=MCP 方法

srv.AddReceivingMiddleware(mcpauth.Middleware(authz))
mux.Handle("/mcp", mcpauth.RequireAuth(authn, nil)(mcp.HTTPHandler(srv)))

// 工具里与普通 HTTP handler 一样:
u, _ := auth.GetUserFromContext(ctx)
```

## 本地 stdio:环境变量(可选)

按规范,stdio 不走 HTTP 授权流程,凭证从环境中取。用户在客户端配置里填 token:

```json
{
  "mcpServers": {
    "exchange": {
      "command": "/usr/local/bin/exchange-mcp",
      "env": { "EXCHANGE_TOKEN": "sk-alice" }
    }
  }
}
```

Server 启动时用**同一个** `Authenticator` 校验,把用户固定注入所有 stdio 请求:

```go
u, err := mcpauth.UserFromEnv(ctx, authn, "EXCHANGE_TOKEN")
if err != nil {
    log.Fatal(err) // 启动即失败,比运行中逐个工具报错更好排查
}
srv.AddReceivingMiddleware(mcpauth.Middleware(authz, mcpauth.WithUser(u)))
app := beauty.New(beauty.WithService(mcp.NewStdioService(srv, "exchange")))
```

登录可有可无(没填 token 就匿名运行)时:

```go
var opts []mcpauth.Option
u, err := mcpauth.UserFromEnv(ctx, authn, "EXCHANGE_TOKEN")
switch {
case err == nil:
    opts = append(opts, mcpauth.WithUser(u))
case !errors.Is(err, mcpauth.ErrNoToken):
    log.Fatal(err) // 填了但无效:不要悄悄降级成匿名
}
srv.AddReceivingMiddleware(mcpauth.Middleware(nil, opts...)) // 匿名时不配 Authorizer,否则会全部拒绝
```

自己用 Go 拉起 stdio server 时,经子进程环境变量传 token:

```go
cmd := exec.Command("exchange-mcp")
cmd.Env = append(os.Environ(), "EXCHANGE_TOKEN="+token)
sess, err := mcp.DialCommand(ctx, "my-agent", cmd)
```

## 本地 stdio:CLI 预登录

适合账号体系复杂、不想让用户手填 token 的产品。登录流程属于应用自己:

1. 提供 `your-mcp login`:唤起浏览器完成 OIDC 登录(可参考 SDK 的 `auth/extauth.PerformOIDCLogin`),
   把 token 存到系统 Keychain 或权限为 `0600` 的本地文件。
2. MCP Server 启动时读出 token,`authn.Authenticate(ctx, token)` 得到用户,交给 `mcpauth.WithUser`。
   之后与环境变量方案完全相同。

## 注意事项

- **TokenInfo 只能经 SDK 中间件进入工具**。用 `mcp.RequireBearerToken` 或 `mcpauth.RequireAuth`;
  换成其它鉴权中间件也能挡住请求,但工具里取不到身份,会话-用户绑定也失效。
- **`TokenInfo.Expiration` 必须非零**,否则一律 401。API Key 没有过期时间,自写 verifier 时要填一个值;
  `mcpauth` 会自动填。
- **配了 `Authorizer` 就是 fail-closed**:没有用户(未经 `RequireAuth`、也没配 `WithUser`)的请求一律拒绝。
- **`WithUser` 只作用于非 HTTP 请求**(stdio、InMemory)。误配在 HTTP 服务上,未认证的 HTTP 请求也不会冒用该身份。
- **stdio 的 token 只在启动时校验一次**。进程存活期间 token 过期或被吊销不会生效;需要及时失效时,
  让客户端重启 server,或改用远程部署。
- 列举类方法(`tools/list` 等)不按权限过滤,授权只作用于调用类方法。

## API 速查

| API | 模块 | 用途 |
|---|---|---|
| `RequireBearerToken(verifier, opts)` | `mcp` | HTTP 中间件:校验 Bearer token,返回 401/403 与 `WWW-Authenticate` |
| `ProtectedResourceMetadataHandler(m)` / `ProtectedResourceMetadataPath` | `mcp` | RFC 9728 元数据端点 |
| `TokenInfoFrom(req)` | `mcp` | 工具里取 token 信息 |
| `WithOAuthHandler(h)` / `WithHTTPClient(c)` | `mcp` | 客户端授权与自定义 HTTP 客户端 |
| `RequireAuth(authn, opts)` / `Verifier(authn)` | `mcpauth` | 用 beauty 认证器保护远程端点 |
| `Middleware(authz, opts...)` | `mcpauth` | 注入 `auth.User` 并按工具授权 |
| `UserFromEnv(ctx, authn, key)` / `WithUser(u)` / `ErrNoToken` | `mcpauth` | stdio 登录(可选) |
| `UserFrom(ti)` | `mcpauth` | 不装 Middleware 时从 TokenInfo 取 `auth.User` |
