# gRPC 服务自动发现与注册

## 概述

本功能实现了基于protobuf定义的gRPC服务的自动发现和注册。当启用此功能时，框架会自动从gRPC Server中读取已注册的protobuf服务，并将每个服务作为独立的服务实例注册到服务发现中心。

## 功能特点

- **自动发现**：无需手动指定ServiceDesc，自动从gRPC Server中读取已注册的服务
- **按服务注册**：每个protobuf服务作为独立的服务注册到注册中心
- **完整元数据**：自动获取服务名称、方法列表、proto文件信息等完整元数据
- **多注册中心支持**：支持同时注册到多个注册中心（etcd、nacos、polaris等）
- **零配置**：只需要在handler中注册服务，框架自动处理服务发现

## 使用方法

### 地域信息配置

为了兼容Polaris等注册中心，框架提供了地域信息配置选项：

```go
grpcServer := grpcserver.New(
    ":58080",
    func(s *grpc.Server) {
        v1.RegisterGreeterServer(s, &GreeterServer{})
    },
    grpcserver.WithServiceName("my-grpc-server"),
    // 设置地域信息，兼容Polaris
    grpcserver.WithRegionInfo("us-west-1", "us-west-1a", "campus-1"),
    grpcserver.WithEnvironment("production"),
    grpcserver.WithWeight(100),
    grpcserver.WithPriority(0),
    grpcserver.WithAutoServiceDiscovery(registries...),
)
```

#### 地域信息选项说明

- `WithRegionInfo(region, zone, campus)`: 设置地域、可用区、园区信息
- `WithEnvironment(env)`: 设置环境信息（如：production、staging、development）
- `WithWeight(weight)`: 设置服务权重（用于负载均衡）
- `WithPriority(priority)`: 设置服务优先级（用于故障转移）

### 基本用法

```go
package main

import (
    "context"
    "log"
    
    "github.com/rushteam/beauty"
    "github.com/rushteam/beauty/pkg/service/discover/etcdv3"
    "github.com/rushteam/beauty/pkg/service/grpcserver"
    grpcpkg "google.golang.org/grpc"
)

func main() {
    // 创建gRPC服务器，启用自动服务发现
    grpcServer := grpcserver.New(
        ":58080",
        func(s *grpcpkg.Server) {
            // 注册protobuf服务
            v1.RegisterGreeterServer(s, &GreeterServer{})
            v1.RegisterUserServiceServer(s, &UserServiceServer{})
        },
        grpcserver.WithServiceName("my-grpc-server"),
        grpcserver.WithMetadata(map[string]string{
            "version": "v1.0",
        }),
        // 设置地域信息，兼容Polaris
        grpcserver.WithRegionInfo("us-west-1", "us-west-1a", "campus-1"),
        grpcserver.WithEnvironment("production"),
        grpcserver.WithWeight(100),
        grpcserver.WithPriority(0),
        // 启用自动服务发现
        grpcserver.WithAutoServiceDiscovery(
            etcdv3.NewRegistry(&etcdv3.Config{
                Endpoints: []string{"127.0.0.1:2379"},
                Prefix:    "/beauty",
                TTL:       10,
            }),
        ),
    )
    
    // 创建应用
    app := beauty.New(
        beauty.WithService(grpcServer),
    )
    
    app.Start(context.Background())
}
```

### 多注册中心支持

```go
grpcServer := grpcserver.New(
    ":58080",
    func(s *grpcpkg.Server) {
        v1.RegisterGreeterServer(s, &GreeterServer{})
        v1.RegisterUserServiceServer(s, &UserServiceServer{})
    },
    grpcserver.WithServiceName("my-grpc-server"),
    grpcserver.WithAutoServiceDiscovery(
        // 注册到etcd
        etcdv3.NewRegistry(&etcdv3.Config{
            Endpoints: []string{"127.0.0.1:2379"},
            Prefix:    "/beauty",
        }),
        // 注册到nacos
        nacos.NewRegistry(&nacos.Config{
            Addr:      []string{"127.0.0.1:8848"},
            Namespace: "default",
            Group:     "DEFAULT_GROUP",
        }),
        // 注册到polaris
        polaris.NewRegistry(&polaris.Config{
            Addresses: []string{"127.0.0.1:8091"},
            Namespace: "default",
        }),
    ),
)
```

## 注册中心中的服务信息

启用自动服务发现后，在注册中心中会看到以下服务：

### 服务列表
- `v1alpha.Greeter` - Greeter服务（包含SayHello方法）
- `v1alpha.UserService` - UserService服务（包含CreateUser、GetUser等方法）

### 服务元数据
每个服务包含以下元数据：
- `kind`: "grpc"
- `protocol`: "GRPC"（自动注入，兼容 Higress 等云原生网关的后端协议识别）
- `methods`: 方法列表，如 `["SayHello"]`
- `proto_file`: proto文件信息，如 `"greeter.proto"`
- `region`: 地域信息，如 `"us-west-1"`
- `zone`: 可用区信息，如 `"us-west-1a"`
- `campus`: 园区信息，如 `"campus-1"`
- `environment`: 环境信息，如 `"production"`
- `weight`: 服务权重，如 `"100"`
- `priority`: 服务优先级，如 `"0"`
- 用户自定义元数据（通过WithMetadata设置）

### 云原生网关兼容（Higress / Envoy）

注册到 Nacos 或 Consul 时，框架自动在实例元数据中注入 `protocol` 字段（值为
`HTTP`/`GRPC`/`HTTPS`/`GRPCS`），使 [Higress](https://higress.io) 等基于 Envoy 的
云原生网关能**自动识别后端协议**，无需额外配置 `higress.io/backend-protocol` 注解。

- gRPC 服务 → `metadata["protocol"] = "GRPC"`
- HTTP 服务 → `metadata["protocol"] = "HTTP"`

如需覆盖自动推断（例如 gRPC 服务使用 TLS），通过 `WithMetadata` 显式设置即可：

```go
grpcserver.WithMetadata(map[string]string{
    "protocol": "GRPCS",  // 显式声明，不会被覆盖
})
```

Higress 侧只需通过 McpBridge 配置 Nacos/Consul 服务来源，即可自动发现 beauty 服务：

```yaml
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  annotations:
    higress.io/destination: my-grpc-server.DEFAULT-GROUP.public.nacos
spec:
  rules:
  - http:
      paths:
      - path: /
        pathType: Prefix
        backend:
          resource:
            apiGroup: networking.higress.io
            kind: McpBridge
            name: default
```

## 双向 TLS（mTLS）与服务发现对齐

mTLS 天然需要两端各有"本端证书 + 私钥"和"校验对端用的 CA"，私钥不能经注册中心下发。
框架的做法是：每个进程只配置一次证书来源（`mtls.Source`），服务端和客户端共用；
注册中心只传递"这个实例的身份是什么"，用于收紧校验。

```go
import "github.com/rushteam/beauty/pkg/security/mtls"

// 证书文件变化时自动热加载（兼容 Kubernetes Secret 挂载），无需重启
src, err := mtls.NewFileSource("/etc/tls/tls.crt", "/etc/tls/tls.key", "/etc/tls/ca.crt")
authz := mtls.AuthorizeMemberOf("prod.example.com") // 只信任本信任域的 SPIFFE ID

// 服务端：要求并校验客户端证书；自动在注册 metadata 中写入
//   tls_mode=mtls、tls_identity=<证书中的 SPIFFE ID>
grpcServer := grpcserver.New(":9000", handler,
    grpcserver.WithMTLS(src, authz),
    grpcserver.WithAutoServiceDiscovery(registries),
)

// 客户端：同一个 src；若实例声明了 tls_identity，还会要求服务端证书身份与之一致
conn, err := grpcclient.Dial("etcd://127.0.0.1:2379/helloworld.Greeter",
    grpcclient.WithMTLS(src, authz))
```

要点：

- **不校验主机名，按身份校验。** 注册中心返回 IP，拨号用的是服务名，都不适合做证书名。
  框架改为"CA 链校验 + `Authorizer` 判定身份"，推荐在证书 URI SAN 中放 SPIFFE ID
  （`spiffe://<信任域>/<路径>`）。内置 `AuthorizeID`、`AuthorizeMemberOf`、`AuthorizeDNS`
  （兼容只有 DNS SAN 的传统证书）、`AuthorizeAll`，也可以自定义函数。
- **注册中心只能收紧，不能放宽。** 本地 `authz` 始终生效。注册中心声明的身份只能让客户端在此基础上
  要求更精确的匹配；声明格式非法时拒绝连接。注册中心无法让客户端接受 `authz` 之外的身份，也无法降级到明文。
- **方法级鉴权。** `grpcserver.WithPeerAuthorizer(fn)` 按方法判定对端证书，拒绝时返回不含细节的
  `PermissionDenied`；业务里可用 `grpcserver.PeerID(ctx)` 取调用方身份。注意 `fn` 也会收到健康检查方法。
- **HTTP 同样适用。** `webserver.WithMTLS` 会额外声明 `scheme=https`；服务发现 HTTP 客户端用
  `resty.WithHTTPMTLS(src, authz)`，它强制走 https（实例没有声明时也不会退回明文），并按实例声明的身份校验。
  不同期望身份使用独立的连接池，按身份 A 校验过的连接不会被期望身份 B 的请求复用。
- **Kubernetes。** 在 Service 上加 `tls_mode` / `tls_identity` 注解即可声明，注册中心会映射到同名 metadata。
  不加注解时只有本地 `authz` 生效。
- **SPIRE 与联邦信任域。** `contrib/spire` 的 `source.MTLSSource()` 返回同样的 `mtls.Source`。
  证书来源实现 `mtls.TrustDomainSource` 时，对端证书只用其 SPIFFE ID 所属信任域的 CA 校验，联邦域的 CA 无法冒充本域身份。
- **测试。** `pkg/security/mtls/mtlstest` 提供内存 CA，可一行签发带 SPIFFE ID 的证书。
- **服务网格。** 证书已由服务网格（Istio、Linkerd sidecar）接管时，业务进程应继续用明文。

## 实现原理

1. **服务发现**：使用gRPC内置的 `GetServiceInfo()` 方法获取已注册的服务信息
2. **信息解析**：解析服务名称、方法列表、proto文件信息等元数据
3. **服务包装**：为每个protobuf服务创建独立的 `ProtoServiceWrapper` 实例
4. **批量注册**：将每个服务分别注册到所有配置的注册中心

## 与传统方式的对比

### 传统方式
```go
// 整个gRPC服务器作为一个服务注册
app := beauty.New(
    beauty.WithService(grpcServer),
    beauty.WithRegistry(etcdRegistry), // 注册整个服务器
)
```

### 自动服务发现方式
```go
// 每个protobuf服务作为独立服务注册
app := beauty.New(
    beauty.WithService(grpcServer),
    // 不需要全局注册，自动服务发现已处理
)
```

## 注意事项

1. **服务名称**：使用protobuf定义的服务名称作为注册的服务名
2. **元数据合并**：服务器级别的元数据会与每个服务的元数据合并
3. **错误处理**：如果服务发现失败，会记录错误但不影响服务器启动
4. **性能影响**：服务发现是异步进行的，不会影响gRPC服务器的启动性能

## 示例项目

完整的使用示例请参考 `examples/grpc-service-discovery/main.go`。
