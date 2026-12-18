# Higress as the Unified Ingress Gateway for Beauty

> 中文版: [higress-gateway.md](higress-gateway.md)

This document describes how to use [Higress](https://higress.io) (a cloud-native API gateway built on Envoy) as the
unified traffic entry point for a beauty microservice cluster, providing automatic service discovery, protocol detection, and routing without configuring each service by hand.

---

## Layered Responsibilities

| Layer | Owned by | Typical capabilities |
|---|---|---|
| External traffic entry | **Higress** | TLS termination, domain routing, CORS, global rate limiting/WAF, gRPC-JSON transcoding, AI gateway |
| Service-level governance | **Beauty middleware** | Business authentication/authorization (auth/authz), service-level circuit breaking/rate limiting, timeouts, accesslog, requestid |
| Business logic | **Beauty Handler** | Your code |

Together the two layers form a **dual line of defense**: the gateway blocks malicious traffic and enforces global policies, while the application layer handles business-level security and resilience.

---

## Prerequisites

- Higress 2.x+ (standalone mode is recommended for a quick trial, or deploy on K8s)
- Nacos 2.x+ (as the service registry; Higress subscribes via gRPC)
- Beauty services registered with Nacos or Consul

---

## Registry Compatibility

Higress connects to registries through McpBridge and supports these types: nacos / nacos2 / nacos3 / zookeeper / consul / eureka / static / dns.
Mapped to beauty's discovery backends:

| beauty backend | Discoverable by Higress | How |
|---|---|---|
| Nacos | Yes | McpBridge `type: nacos2`, reads the instance metadata `protocol` |
| Consul | Yes | McpBridge `type: consul`, reads the service meta `protocol`; see [Consul](#consul) |
| K8s | Yes, no McpBridge needed | beauty's k8s backend reads native Services, so the Ingress points at the K8s Service directly; set the protocol via the Service port name (e.g. `grpc-xxx`) or the `higress.io/backend-protocol` annotation |
| etcd | No | Higress has no etcd registry type |
| Polaris | No | Higress has no Polaris registry type |
| Any | static / dns | Addresses are hard-coded in McpBridge; instance changes and metadata are not tracked; set the protocol with the McpBridge `protocol` field |

Services on etcd / Polaris can additionally register with Nacos for Higress: `beauty.WithRegistry` can be called
multiple times, and internal calls keep using the original registry.

---

## How It Works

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

1. When a Beauty service starts, it registers with Nacos and automatically injects `protocol=GRPC/HTTP` into the instance metadata
2. Higress subscribes to the Nacos service list via McpBridge
3. Higress reads the instance's `metadata["protocol"]` to determine the backend protocol
4. When a request reaches Higress, it is routed to the target service according to the Ingress rules

---

## Quick Start (Nacos)

### 1. Register the Beauty Service with Nacos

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
            // register your gRPC services
        },
            grpcserver.WithServiceName("user-svc"),
        )),
    )
    app.Start(context.Background())
}
```

After registration, the instance metadata in Nacos automatically contains:
```json
{
  "kind": "grpc",
  "protocol": "GRPC"
}
```

### 2. Configure the Higress McpBridge (Connect to Nacos)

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

### 3. Create an Ingress Route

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

Done. Higress automatically discovers `user-svc` from Nacos, reads `protocol=GRPC`, and forwards requests using the gRPC protocol.

---

## Exposing gRPC Services

### Exposing gRPC Directly

If clients send gRPC requests directly (e.g. gRPC-Web or service-to-service calls), Higress automatically selects gRPC forwarding based on
`metadata["protocol"]=GRPC`, with no extra annotations needed.

### gRPC-JSON Transcoding (HTTP Clients Calling gRPC Services)

When HTTP clients need to call a gRPC backend, use Higress's gRPC-JSON transcoding capability:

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

The client sends an HTTP JSON request → Higress automatically converts it to gRPC → the beauty gRPC service handles it.

---

## Exposing HTTP Services

HTTP services are even simpler — beauty registers them with `protocol=HTTP`, and Higress forwards over HTTP by default:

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

> **Do not register HTTP and gRPC instances under the same service name.** Higress generates a single port per
> service and takes the protocol from the first instance's `protocol`, so mixing them sends some requests with the
> wrong protocol. The default names `http-server` / `grpc-server` already differ; keep them distinct when you set
> `WithServiceName` yourself (e.g. `user-api` / `user-rpc`).

---

## Version Routing / Canary Release

Inject a version label through the beauty service's metadata:

```go
beauty.WithService(grpcserver.New(":9001", registerFn,
    grpcserver.WithServiceName("user-svc"),
    grpcserver.WithVersion("v2"),
))
```

The instance metadata in Nacos becomes `{"kind":"grpc","protocol":"GRPC","version":"v2"}`.

Combined with the label-routing plugin in Higress, you can direct traffic to instances of the matching version
based on a version identifier in a header / cookie, achieving a canary release. For configuration details see the
[Higress label routing docs](https://higress.io/docs/latest/user/annotation-use-case/#configure-canary-release).

---

## Relationship with the beauty xDS Client

beauty provides the following modes for inter-service calls:

| Mode | Use case | How to use |
|---|---|---|
| **beauty internal discovery** | Service-to-service within the cluster | `grpcclient.Dial("nacos://host/svc")` |
| **Forwarded via Higress** | External traffic entry / cross-cluster | Client → Higress → beauty service |
| **xDS mode** | Inside an Istio mesh | `grpcclient.Dial("xds:///svc")` |

The three do not conflict:
- Internal service-to-service calls use beauty's built-in discovery (low latency, direct connection)
- External entry goes through Higress (unified authentication, rate limiting, TLS)
- If Istio is also deployed, xDS mode lets beauty services be managed by the mesh as well

---

## Consul

Usage with Consul is similar; change the McpBridge configuration to:

```yaml
spec:
  registries:
  - name: my-consul
    type: consul
    domain: 127.0.0.1
    port: 8500
    consulDatacenter: dc1
    # Optional: only discover services carrying this tag. If set, beauty must register with the same tag,
    # otherwise no service is discovered at all.
    consulServiceTag: beauty
```

On the beauty side, tag registered instances with `consul.Config.Tags` (registration only; beauty's own Find/Watch
are not filtered):

```go
registry := consul.NewRegistry(&consul.Config{
    Addr:       "127.0.0.1:8500",
    Datacenter: "dc1",
    Tags:       []string{"beauty"},
})
// or via URL: consul://127.0.0.1:8500?datacenter=dc1&tag=beauty
```

Ingress destination format: `<service-name>.<datacenter>.consul` (underscores become hyphens), e.g. `user-svc.dc1.consul`.

beauty services likewise automatically inject the `protocol` metadata when registering with Consul. Higress only
discovers instances whose health checks are passing; beauty reports a TTL pass right after registering, so there is
no wait for the first heartbeat.

---

## TLS / mTLS Backends

The following is based on the Higress source (`pkg/ingress/kube/annotations/upstreamtls.go`, `registry/*/watcher.go`);
the mTLS part has not yet been verified end to end on a real cluster.

### One-way TLS

When the server uses `WithTLS` / `WithTLSConfig` / `WithMTLS`, beauty adds `tls_mode` to the registered metadata
and registers `protocol` as `GRPCS` / `HTTPS`. However, for services discovered through Nacos / Consul, Higress does
**not** originate TLS based on `protocol` alone (only the static / dns types generate TLS settings automatically).
You still need to declare it on the Ingress:

```yaml
metadata:
  annotations:
    higress.io/destination: user-svc.DEFAULT-GROUP.public.nacos
    higress.io/backend-protocol: "GRPCS"   # use "HTTPS" for HTTP services
```

If you configure certificates directly with `grpcserver.WithGrpcServerOptions(grpc.Creds(...))`, beauty cannot detect
it; set `grpcserver.WithMetadata(map[string]string{"protocol": "GRPCS"})` yourself.

### Mutual TLS (mTLS)

When the server requires client certificates via `WithMTLS`, Higress must also present a certificate issued by the
same trust root:

1. Issue a client certificate for Higress with a SPIFFE ID in its URI SAN (e.g.
   `spiffe://prod.example.com/gateway/higress`), stored in a Secret in the Ingress namespace containing `tls.crt`,
   `tls.key` and `ca.crt` (used to verify the backend certificate).
2. Declare the backend protocol and client certificate on the Ingress:

```yaml
metadata:
  annotations:
    higress.io/destination: user-svc.DEFAULT-GROUP.public.nacos
    higress.io/backend-protocol: "GRPCS"
    higress.io/proxy-ssl-secret: "higress-system/higress-client-mtls"
    higress.io/proxy-ssl-verify: "on"
```

3. The server's `Authorizer` must allow Higress's identity. `mtls.AuthorizeMemberOf("prod.example.com")` allows the
   whole trust domain; to allow only the gateway use
   `mtls.AuthorizeID(mtls.MustParseID("spiffe://prod.example.com/gateway/higress"))`.

Notes:

- Higress verifies only the backend certificate chain and does not match SANs, so beauty server certificates that
  carry only a SPIFFE ID and no DNS name pass verification. `proxy-ssl-name` with `proxy-ssl-server-name: "on"` only
  sets SNI, which beauty servers do not rely on.
- Rotate the client certificate regularly, e.g. by having cert-manager issue it into that Secret.
- Once mTLS is enabled on the server, callers that present no certificate (including HTTP health probes) are rejected
  during the handshake.

---

## FAQ

### Q: Higress returns 502 and the gRPC service does not respond

Check whether the instance metadata in Nacos contains `protocol=GRPC`. If it doesn't, your beauty version is too old
(this feature was added in v0.7.4+). Upgrade beauty or set it manually:

```go
grpcserver.WithMetadata(map[string]string{"protocol": "GRPC"})
```

If the service has TLS enabled, also add `higress.io/backend-protocol: "GRPCS"` to the Ingress; see
[TLS / mTLS Backends](#tls--mtls-backends).

### Q: Can Higress automatically generate a route for every Nacos service?

Yes. Higress supports a "service-source routing" feature (dynamic matching based on the serviceId in the path);
see [Higress dynamic routing](https://github.com/alibaba/higress/issues/459).

### Q: Will Higress drop requests during a beauty service's graceful shutdown?

No. beauty's shutdown order is: deregister from Nacos first → wait for drainDelay (default 5s, giving Higress time
to notice the instance going offline) → stop the service. Combined with Higress's health checks (subscribed to Nacos change notifications),
this achieves zero packet loss during rolling releases.

### Q: How does this order relative to the beauty middleware chain?

The full path a request travels through:

```
Client → Higress(WAF/rate limiting/TLS/CORS) → Beauty(accesslog→requestid→recovery→auth→handler)
```

It is recommended to put global policies (IP allow/deny lists, HTTP-flood (CC) protection) in Higress wasm plugins, and business-level policies (JWT authentication, RBAC)
in beauty middleware.

---

## Further Reading

- [Higress AI gateway integration](higress-ai-gateway-en.md) — LLM request proxying + MCP endpoint exposure
- [examples/higress-ai](../examples/higress-ai/) — runnable AI integration example
