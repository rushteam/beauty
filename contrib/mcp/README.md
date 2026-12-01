# contrib/mcp —— Model Context Protocol 集成(独立模块)

把你的服务能力暴露成 **MCP 工具/资源/提示**,让 AI 客户端(Claude、IDE、各类 Agent)调用;
也可作为 **MCP 客户端**消费别的 server。薄封装官方 `github.com/modelcontextprotocol/go-sdk`——
工具入参/出参的 **JSON Schema 由 SDK 泛型自动反射生成**,协议/传输/会话跟随官方演进。不 import beauty 核心。

```bash
go get github.com/rushteam/beauty/contrib/mcp@latest
```

## Server:暴露工具(struct→schema 自动反射)

```go
import "github.com/rushteam/beauty/contrib/mcp"

srv := mcp.NewServer("beauty-exchange", "1.0.0")

type PriceIn struct {
    Symbol string `json:"symbol" jsonschema:"交易对,如 BTC_USDT"`
}
mcp.AddTool(srv, &mcp.Tool{Name: "get_price", Description: "查询交易对最新价"},
    func(ctx context.Context, req *mcp.CallToolRequest, in PriceIn) (*mcp.CallToolResult, any, error) {
        return mcp.Text(lookup(in.Symbol)), nil, nil
    })
// In 结构体的字段(json/jsonschema 标签)→ SDK 自动生成入参 JSON Schema,无需手写。
```

## 两种部署

**远程(Streamable HTTP)**——挂到 beauty webserver:

```go
mux.Handle("/mcp", mcp.HTTPHandler(srv)) // 需要授权见下文「授权(OAuth)」
app := beauty.New(beauty.WithWebServer(":8080", mux))
```

**本地工具(stdio)**——被 Claude Desktop 等拉起;`Service` 结构上满足 `beauty.Service`:

```go
app := beauty.New(beauty.WithService(mcp.NewStdioService(srv, "exchange")))
// 或直接:mcp.NewStdioService(srv, "x").Start(ctx)
```

## Client:消费别的 MCP server

```go
sess, _ := mcp.DialHTTP(ctx, "my-agent", "https://host/mcp")   // 远程
// sess, _ := mcp.DialCommand(ctx, "my-agent", exec.Command("some-mcp-server"))  // 拉子进程
defer sess.Close()

tools, _ := sess.ListTools(ctx, nil)
res, _ := sess.CallTool(ctx, &mcp.CallToolParams{Name: "get_price", Arguments: map[string]any{"symbol": "BTC_USDT"}})
```

## 授权(OAuth)

遵循 [MCP Authorization](https://modelcontextprotocol.io/specification/latest/basic/authorization):
MCP server 是 OAuth 2.1 **资源服务器**,只校验 token;签发 token 的授权服务器(Keycloak、Auth0、
Casdoor、自建…)由你提供。stdio 传输不走 OAuth,按规范用环境变量传凭证(可选,见 `contrib/mcpauth`)。
各部署场景的选型与完整写法见 [docs/mcp-auth.md](../../docs/mcp-auth.md)。

**Server:校验 Bearer token + 暴露受保护资源元数据(RFC 9728)**

```go
base := "https://api.example.com"

// 校验逻辑是 policy:JWT 验签 / token introspection 都行。
verify := func(ctx context.Context, token string, r *http.Request) (*mcp.TokenInfo, error) {
    claims, err := parseJWT(token)
    if err != nil {
        return nil, fmt.Errorf("%w: %v", mcp.ErrInvalidToken, err) // → 401
    }
    return &mcp.TokenInfo{
        UserID:     claims.Subject,    // 非空时 SDK 会把会话绑定到该用户,防会话劫持
        Scopes:     claims.Scopes,
        Expiration: claims.ExpiresAt,  // 必填,零值一律 401
    }, nil
}

mux.Handle(mcp.ProtectedResourceMetadataPath, mcp.ProtectedResourceMetadataHandler(&mcp.ProtectedResourceMetadata{
    Resource:             base + "/mcp",
    AuthorizationServers: []string{"https://auth.example.com"},
    ScopesSupported:      []string{"mcp:tools"},
}))
mux.Handle("/mcp", mcp.RequireBearerToken(verify, &mcp.BearerTokenOptions{
    ResourceMetadataURL: base + mcp.ProtectedResourceMetadataPath, // 写进 401 的 WWW-Authenticate
    Scopes:              []string{"mcp:tools"},                    // 缺任一 → 403
})(mcp.HTTPHandler(srv)))
```

**工具内细粒度授权**:`mcp.TokenInfoFrom(req)` 取调用者身份与 scope。

```go
func(ctx context.Context, req *mcp.CallToolRequest, in OrderIn) (*mcp.CallToolResult, any, error) {
    ti := mcp.TokenInfoFrom(req)
    if ti == nil || !slices.Contains(ti.Scopes, "orders:write") {
        return nil, nil, errors.New("forbidden")
    }
    // ti.UserID ...
}
```

> 必须用 `mcp.RequireBearerToken`(或 SDK 的 `auth.RequireBearerToken`)。换成其它鉴权中间件
> 虽然也能挡住请求,但 TokenInfo 不会进入 context:`TokenInfoFrom` 返回 nil,会话-用户绑定也失效。

**复用 beauty 核心的认证/授权**:已经用 `pkg/middleware/auth` 保护普通 HTTP 接口的,
不要为 MCP 再写一套,用胶水模块 [`contrib/mcpauth`](../mcpauth):同一个 `Authenticator` 校验 token、
同一个 `Authorizer` 按工具授权,工具里用 `auth.GetUserFromContext(ctx)` 取用户。

```go
srv.AddReceivingMiddleware(mcpauth.Middleware(authz))
mux.Handle("/mcp", mcpauth.RequireAuth(authn, opts)(mcp.HTTPHandler(srv)))
```

**Client:连受保护的 server**

```go
// 标准 OAuth:收到 401/403 时由 handler 走授权流程拿 token,传输层自动重试。
h, _ := auth.NewAuthorizationCodeHandler(&auth.AuthorizationCodeHandlerConfig{ /* ... */ }) // 授权码 + PKCE
// 机器对机器可用 extauth.NewClientCredentialsHandler(...)(均来自 go-sdk/auth)
sess, _ := mcp.DialHTTP(ctx, "my-agent", "https://api.example.com/mcp", mcp.WithOAuthHandler(h))

// 或自带 http.Client(超时、代理、mTLS、自定义 RoundTripper 塞固定 token 等)
sess, _ = mcp.DialHTTP(ctx, "my-agent", endpoint, mcp.WithHTTPClient(hc))
```

`DialOption` 只开放这两项;需要 SDK 传输层的其它参数(重试次数、关闭独立 SSE 流等)时,
自建 `StreamableClientTransport` 并用 `mcp.Connect` 连接。

## 边界

工具/资源的业务逻辑、token 如何校验、授权服务器、具体 schema 都是 policy;
本包只做"协议 + 注册 + 传输 + 授权接线 + beauty 挂载"。单测用 SDK 的 InMemory 传输 + httptest 做端到端
(注册/列举/调用 + struct→schema 反射 + 401/403/元数据/客户端 OAuth 重试/工具内取身份),`-race` 通过。
