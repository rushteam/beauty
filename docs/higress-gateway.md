# Higress 作为 Beauty 统一入口网关

本文档介绍如何将 [Higress](https://higress.io)（基于 Envoy 的云原生 API 网关）作为
beauty 微服务集群的统一流量入口，实现自动服务发现、协议识别与路由，无需手动逐服务配置。

---

## 分层职责

| 层 | 由谁负责 | 典型能力 |
|---|---|---|
| 外部流量入口 | **Higress** | TLS 终止、域名路由、CORS、全局限流/WAF、gRPC-JSON transcoding、AI 网关 |
| 服务级治理 | **Beauty 中间件** | 业务鉴权(auth/authz)、服务级熔断/限流、超时、accesslog、requestid |
| 业务逻辑 | **Beauty Handler** | 你的代码 |

两层配合形成**双重防线**：网关拦截恶意流量和全局策略，应用层处理业务级安全与韧性。

---

## 接入客户端指纹与签名防重放

[BotGuard 网关示例](../examples/botguard/README.md)演示如何在终止客户端 TLS 的入口采集 JA4 和 HTTP/2 指纹，供 Beauty 的签发准入、风险评分和签名防重放中间件使用。

保留 Higress 路由时，可让采集代理终止外部 TLS，再转发到私有 Higress 入口。Beauty 信任的是与它直连的 Higress 地址，因此该入口只能接收受控采集代理的流量。若同一 Higress 接受公网请求，公网监听器必须在转发前清除这两个头，且不得绕过私有入口的访问限制。

若部署的 Higress 数据面支持 Envoy TLS Inspector 的 JA4 功能，可以直接在外部 TLS listener 启用 `enable_ja4_fingerprinting`，并通过对应路由的 `request_headers_to_add` 以 `OVERWRITE_IF_EXISTS_OR_ADD` 写入 `x-tls-ja4: %TLS_JA4_FINGERPRINT%`。同时移除公网请求原带的 `x-http2-akamai`。确认 formatter 和 listener 设置已出现在目标实例的生效配置中。常规 HTTP/Wasm 过滤器接收的是解码后的请求，完整 HTTP/2 指纹仍需在首个接收客户端 HTTP/2 帧的入口采集。[Envoy TLS Inspector](https://www.envoyproxy.io/docs/envoy/latest/api-v3/extensions/filters/listener/tls_inspector/v3/tls_inspector.proto) · [Envoy HTTP/2 指纹跟踪](https://github.com/envoyproxy/envoy/issues/48679)

## 前置条件

- Higress 2.x+（推荐 standalone 模式快速体验，或 K8s 部署）
- Nacos 2.x+（作为服务注册中心，Higress 通过 gRPC 订阅）
- Beauty 服务使用 Nacos 或 Consul 注册

---

## 注册中心兼容性

Higress 通过 McpBridge 对接注册中心，支持的类型为 nacos / nacos2 / nacos3 / zookeeper / consul / eureka / static / dns。
对应到 beauty 的服务发现后端：

| beauty 后端 | Higress 能否发现 | 方式 |
|---|---|---|
| Nacos | 能 | McpBridge `type: nacos2`，读取实例 metadata `protocol` |
| Consul | 能 | McpBridge `type: consul`，读取服务 meta `protocol`，见 [Consul 场景](#consul-场景) |
| K8s | 能，无需 McpBridge | beauty 的 k8s 后端本身读原生 Service，Ingress 直接指向 K8s Service；协议用 Service 端口名（如 `grpc-xxx`）或 `higress.io/backend-protocol` 注解指定 |
| etcd | 不能 | Higress 没有 etcd 注册中心类型 |
| 北极星 | 不能 | Higress 没有北极星注册中心类型 |
| 任意 | static / dns | 地址写死在 McpBridge 中，不感知实例上下线与 metadata，协议用 McpBridge 的 `protocol` 字段指定 |

使用 etcd / 北极星的服务可以同时注册到 Nacos 供 Higress 发现：`beauty.WithRegistry` 可调用多次，
内部调用仍走原注册中心。

---

## 工作原理

```
┌─────────┐       ┌──────────────┐       ┌─────────┐
│  Client  │──────▶│   Higress    │──────▶│ Beauty  │
│          │       │  (Gateway)   │       │ Service │
└─────────┘       └──────┬───────┘       └────┬────┘
                          │                     │
                          │ McpBridge            │ Register
                          ▼                     ▼
                   ┌─────────────┐       ┌─────────────┐
                   │   Nacos     │◀──────│   Nacos     │
                   │ (subscribe) │       │ (publish)   │
                   └─────────────┘       └─────────────┘
```

1. Beauty 服务启动时注册到 Nacos，自动在实例元数据中注入 `protocol=GRPC/HTTP`
2. Higress 通过 McpBridge 订阅 Nacos 服务列表
3. Higress 读取实例 `metadata["protocol"]` 确定后端协议
4. 请求到达 Higress 时按 Ingress 规则路由到目标服务

---

## 快速开始（Nacos 场景）

### 1. Beauty 服务注册到 Nacos

```go
package main

import (
    "context"
    "github.com/rushteam/beauty"
    "github.com/rushteam/beauty/pkg/service/discover/nacos"
    "github.com/rushteam/beauty/pkg/service/grpcserver"
    "google.golang.org/grpc"
)

func main() {
    registry := nacos.NewRegistry(&nacos.Config{
        Addr:      []string{"127.0.0.1:8848"},
        Namespace: "public",
        Group:     "DEFAULT_GROUP",
    })

    app := beauty.New(
        beauty.WithRegistry(registry),
        beauty.WithService(grpcserver.New(":9001", func(s *grpc.Server) {
            // 注册你的 gRPC 服务
        },
            grpcserver.WithServiceName("user-svc"),
        )),
    )
    app.Start(context.Background())
}
```

服务注册后，Nacos 中实例元数据自动包含：
```json
{
  "kind": "grpc",
  "protocol": "GRPC"
}
```

### 2. 配置 Higress McpBridge（连接 Nacos）

```yaml
apiVersion: networking.higress.io/v1
kind: McpBridge
metadata:
  name: default
  namespace: higress-system
spec:
  registries:
  - name: my-nacos
    type: nacos2
    domain: 127.0.0.1
    port: 8848
    nacosNamespaceId: public
    nacosGroups:
    - DEFAULT_GROUP
```

### 3. 创建 Ingress 路由

```yaml
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  annotations:
    higress.io/destination: user-svc.DEFAULT-GROUP.public.nacos
  name: user-svc-route
spec:
  ingressClassName: higress
  rules:
  - host: api.example.com
    http:
      paths:
      - path: /user
        pathType: Prefix
        backend:
          resource:
            apiGroup: networking.higress.io
            kind: McpBridge
            name: default
```

完成。Higress 会自动从 Nacos 发现 `user-svc`，读取 `protocol=GRPC`，用 gRPC 协议转发请求。

---

## gRPC 服务暴露

### 直接暴露 gRPC

如果客户端直接发 gRPC 请求（如 gRPC-Web 或服务间调用），Higress 会根据
`metadata["protocol"]=GRPC` 自动选择 gRPC 转发，无需额外注解。

### gRPC-JSON Transcoding（HTTP 客户端调 gRPC 服务）

当 HTTP 客户端需要调用 gRPC 后端时，使用 Higress 的 gRPC-JSON transcoding 能力：

```yaml
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  annotations:
    higress.io/destination: user-svc.DEFAULT-GROUP.public.nacos
    higress.io/backend-protocol: "GRPC"
  name: user-svc-grpc
spec:
  ingressClassName: higress
  rules:
  - host: api.example.com
    http:
      paths:
      - path: /api.user.v1.UserService
        pathType: Prefix
        backend:
          resource:
            apiGroup: networking.higress.io
            kind: McpBridge
            name: default
```

客户端发 HTTP JSON 请求 → Higress 自动转为 gRPC → beauty gRPC 服务处理。

---

## HTTP 服务暴露

HTTP 服务更简单——beauty 注册时 `protocol=HTTP`，Higress 默认用 HTTP 转发：

```yaml
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  annotations:
    higress.io/destination: web-svc.DEFAULT-GROUP.public.nacos
  name: web-svc-route
spec:
  ingressClassName: higress
  rules:
  - host: api.example.com
    http:
      paths:
      - path: /web
        pathType: Prefix
        backend:
          resource:
            apiGroup: networking.higress.io
            kind: McpBridge
            name: default
```

> **同一个服务名不要同时注册 HTTP 和 gRPC 实例。** Higress 为每个服务只生成一个端口，
> 协议取第一个实例的 `protocol`，混用会导致部分请求用错协议。默认服务名 `http-server` /
> `grpc-server` 本身不同，自定义 `WithServiceName` 时注意区分（如 `user-api` / `user-rpc`）。

---

## 版本路由 / 灰度发布

通过 beauty 服务的 metadata 注入 version 标签：

```go
beauty.WithService(grpcserver.New(":9001", registerFn,
    grpcserver.WithServiceName("user-svc"),
    grpcserver.WithVersion("v2"),
))
```

Nacos 中实例 metadata 为 `{"kind":"grpc","protocol":"GRPC","version":"v2"}`。

在 Higress 中配合标签路由插件，可以按 header / cookie 中的版本标识将流量导向对应
版本的实例，实现灰度发布。具体配置参见
[Higress 标签路由文档](https://higress.io/docs/latest/user/annotation-use-case/#configure-canary-release)。

---

## 与 beauty xDS 客户端的关系

beauty 提供两种服务间调用模式：

| 模式 | 适用场景 | 使用方式 |
|---|---|---|
| **beauty 内部发现** | 集群内 service-to-service | `grpcclient.Dial("nacos://host/svc")` |
| **经 Higress 转发** | 外部流量入口 / 跨集群 | 客户端 → Higress → beauty 服务 |
| **xDS 模式** | Istio 网格内 | `grpcclient.Dial("xds:///svc")` |

三者不冲突：
- 内部服务间调用走 beauty 自带发现（低延迟，直连）
- 外部入口走 Higress（统一鉴权、限流、TLS）
- 若同时部署 Istio，xDS 模式让 beauty 服务也受 mesh 管理

---

## Consul 场景

Consul 用法类似，McpBridge 配置改为：

```yaml
spec:
  registries:
  - name: my-consul
    type: consul
    domain: 127.0.0.1
    port: 8500
    consulDatacenter: dc1
    # 可选：只发现带该 tag 的服务。配置后 beauty 注册时必须带上同名 tag，否则一个服务都发现不了
    consulServiceTag: beauty
```

beauty 侧通过 `consul.Config.Tags` 给注册的实例打 tag（只作用于注册，不影响 beauty 自己的 Find/Watch）：

```go
registry := consul.NewRegistry(&consul.Config{
    Addr:       "127.0.0.1:8500",
    Datacenter: "dc1",
    Tags:       []string{"beauty"},
})
// 或 URL 方式：consul://127.0.0.1:8500?datacenter=dc1&tag=beauty
```

Ingress destination 格式：`服务名.数据中心.consul`（下划线替换为连字符），例如 `user-svc.dc1.consul`。

beauty 服务注册到 Consul 时同样自动注入 `protocol` 元数据。Higress 只发现健康检查为 passing 的实例，
beauty 注册后会立即上报一次 TTL passing，无需等待首次心跳。

---

## TLS / mTLS 后端

以下根据 Higress 源码（`pkg/ingress/kube/annotations/upstreamtls.go`、`registry/*/watcher.go`）整理，
mTLS 部分尚未在真实集群端到端验证。

### 单向 TLS

服务端使用 `WithTLS` / `WithTLSConfig` / `WithMTLS` 时，beauty 注册的 metadata 会带上 `tls_mode`，
`protocol` 自动登记为 `GRPCS` / `HTTPS`。但对 Nacos / Consul 发现的服务，Higress **不会**仅凭
`protocol` 发起 TLS（只有 static / dns 类型会自动生成 TLS 配置），仍需在 Ingress 上声明：

```yaml
metadata:
  annotations:
    higress.io/destination: user-svc.DEFAULT-GROUP.public.nacos
    higress.io/backend-protocol: "GRPCS"   # HTTP 服务用 "HTTPS"
```

直接用 `grpcserver.WithGrpcServerOptions(grpc.Creds(...))` 配置证书时 beauty 无法感知，
需要自行 `grpcserver.WithMetadata(map[string]string{"protocol": "GRPCS"})`。

### 双向 TLS（mTLS）

服务端用 `WithMTLS` 要求客户端证书时，Higress 也必须出示由同一信任根签发的证书：

1. 为 Higress 签发客户端证书，URI SAN 写 SPIFFE ID（如 `spiffe://prod.example.com/gateway/higress`），
   放进 Ingress 所在命名空间的 Secret，包含 `tls.crt`、`tls.key`、`ca.crt`（用于校验后端证书）。
2. Ingress 上声明后端协议和客户端证书：

```yaml
metadata:
  annotations:
    higress.io/destination: user-svc.DEFAULT-GROUP.public.nacos
    higress.io/backend-protocol: "GRPCS"
    higress.io/proxy-ssl-secret: "higress-system/higress-client-mtls"
    higress.io/proxy-ssl-verify: "on"
```

3. 服务端的 `Authorizer` 要放行 Higress 的身份。`mtls.AuthorizeMemberOf("prod.example.com")`
   放行整个信任域；只想放行网关时用 `mtls.AuthorizeID(mtls.MustParseID("spiffe://prod.example.com/gateway/higress"))`。

注意事项：

- Higress 校验后端证书时只校验证书链，不比对 SAN，因此 beauty 只带 SPIFFE ID、不带 DNS 名的服务端证书可以通过校验。
  `proxy-ssl-name` 配合 `proxy-ssl-server-name: "on"` 只用于设置 SNI，beauty 服务端不依赖 SNI。
- 客户端证书需要定期轮换，可用 cert-manager 等工具签发到上述 Secret。
- 服务端开启 mTLS 后，不出示证书的调用方（包括 HTTP 健康探针）会在握手阶段被拒绝。

---

## 常见问题

### Q: Higress 报 502，gRPC 服务无响应

检查 Nacos 中实例的 metadata 是否包含 `protocol=GRPC`。如果没有，说明 beauty 版本过旧
（此功能在 v0.7.4+ 加入）。升级 beauty 或手动设置：

```go
grpcserver.WithMetadata(map[string]string{"protocol": "GRPC"})
```

如果服务开启了 TLS，还要在 Ingress 上加 `higress.io/backend-protocol: "GRPCS"`，见 [TLS / mTLS 后端](#tls--mtls-后端)。

### Q: 能否让 Higress 自动为每个 Nacos 服务生成路由？

可以。Higress 支持"服务来源路由"功能（基于 path 中的 serviceId 动态匹配），
参见 [Higress 动态路由](https://github.com/alibaba/higress/issues/459)。

### Q: beauty 服务优雅停机时 Higress 会丢请求吗？

不会。beauty 停机顺序是：先从 Nacos 注销 → 等 drainDelay（默认 5s，让 Higress
感知实例下线）→ 停止服务。配合 Higress 的健康检查（订阅 Nacos 变更通知），
实现滚动发布零丢包。

### Q: 与 beauty 中间件链的顺序？

请求流经的完整链路：

```
Client → Higress(WAF/限流/TLS/CORS) → Beauty(accesslog→requestid→recovery→auth→handler)
```

建议全局策略（IP黑白名单、CC防护）放 Higress wasm 插件，业务级策略（JWT鉴权、RBAC）
放 beauty 中间件。

---

## 延伸阅读

- [Higress AI 网关集成](higress-ai-gateway.md) — LLM 请求代理 + MCP 端点暴露
- [examples/higress-ai](../examples/higress-ai/) — 可运行的 AI 集成示例
