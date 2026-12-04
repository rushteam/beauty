# gRPC Service Auto-Discovery and Registration

## Overview

This feature implements automatic discovery and registration of gRPC services defined via protobuf. When enabled, the framework automatically reads registered protobuf services from the gRPC Server and registers each service as an independent service instance with the service discovery center.

## Features

- **Automatic discovery**: No need to manually specify ServiceDesc; services are read automatically from the gRPC Server
- **Per-service registration**: Each protobuf service is registered independently with the registry
- **Complete metadata**: Automatically collects service name, method list, proto file info, and other metadata
- **Multi-registry support**: Supports simultaneous registration to multiple registries (etcd, nacos, polaris, etc.)
- **Zero configuration**: Just register services in the handler; the framework handles service discovery automatically

## Usage

### Region Information Configuration

To support registries such as Polaris, the framework provides region information configuration options:

```go
grpcServer := grpcserver.New(
    ":58080",
    func(s *grpc.Server) {
        v1.RegisterGreeterServer(s, &GreeterServer{})
    },
    grpcserver.WithServiceName("my-grpc-server"),
    // Set region info for Polaris compatibility
    grpcserver.WithRegionInfo("us-west-1", "us-west-1a", "campus-1"),
    grpcserver.WithEnvironment("production"),
    grpcserver.WithWeight(100),
    grpcserver.WithPriority(0),
    grpcserver.WithAutoServiceDiscovery(registries...),
)
```

#### Region Information Options

- `WithRegionInfo(region, zone, campus)`: Set region, availability zone, and campus information
- `WithEnvironment(env)`: Set environment (e.g., production, staging, development)
- `WithWeight(weight)`: Set service weight (for load balancing)
- `WithPriority(priority)`: Set service priority (for failover)

### Basic Usage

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
    // Create gRPC server with auto service discovery enabled
    grpcServer := grpcserver.New(
        ":58080",
        func(s *grpcpkg.Server) {
            // Register protobuf services
            v1.RegisterGreeterServer(s, &GreeterServer{})
            v1.RegisterUserServiceServer(s, &UserServiceServer{})
        },
        grpcserver.WithServiceName("my-grpc-server"),
        grpcserver.WithMetadata(map[string]string{
            "version": "v1.0",
        }),
        // Set region info for Polaris compatibility
        grpcserver.WithRegionInfo("us-west-1", "us-west-1a", "campus-1"),
        grpcserver.WithEnvironment("production"),
        grpcserver.WithWeight(100),
        grpcserver.WithPriority(0),
        // Enable auto service discovery
        grpcserver.WithAutoServiceDiscovery(
            etcdv3.NewRegistry(&etcdv3.Config{
                Endpoints: []string{"127.0.0.1:2379"},
                Prefix:    "/beauty",
                TTL:       10,
            }),
        ),
    )
    
    // Create application
    app := beauty.New(
        beauty.WithService(grpcServer),
    )
    
    app.Start(context.Background())
}
```

### Multi-Registry Support

```go
grpcServer := grpcserver.New(
    ":58080",
    func(s *grpcpkg.Server) {
        v1.RegisterGreeterServer(s, &GreeterServer{})
        v1.RegisterUserServiceServer(s, &UserServiceServer{})
    },
    grpcserver.WithServiceName("my-grpc-server"),
    grpcserver.WithAutoServiceDiscovery(
        // Register to etcd
        etcdv3.NewRegistry(&etcdv3.Config{
            Endpoints: []string{"127.0.0.1:2379"},
            Prefix:    "/beauty",
        }),
        // Register to nacos
        nacos.NewRegistry(&nacos.Config{
            Addr:      []string{"127.0.0.1:8848"},
            Namespace: "default",
            Group:     "DEFAULT_GROUP",
        }),
        // Register to polaris
        polaris.NewRegistry(&polaris.Config{
            Addresses: []string{"127.0.0.1:8091"},
            Namespace: "default",
        }),
    ),
)
```

## Service Information in the Registry

After enabling auto service discovery, the following services appear in the registry:

### Service List
- `v1alpha.Greeter` - Greeter service (includes SayHello method)
- `v1alpha.UserService` - UserService (includes CreateUser, GetUser, and other methods)

### Service Metadata
Each service includes the following metadata:
- `kind`: "grpc"
- `methods`: Method list, e.g. `["SayHello"]`
- `proto_file`: Proto file info, e.g. `"greeter.proto"`
- `region`: Region info, e.g. `"us-west-1"`
- `zone`: Availability zone info, e.g. `"us-west-1a"`
- `campus`: Campus info, e.g. `"campus-1"`
- `environment`: Environment info, e.g. `"production"`
- `weight`: Service weight, e.g. `"100"`
- `priority`: Service priority, e.g. `"0"`
- User-defined metadata (set via WithMetadata)

## Mutual TLS (mTLS) Aligned with Service Discovery

mTLS inherently requires each side to have its own certificate + private key and a CA to verify the peer; private keys can never travel through a registry. Beauty configures one certificate source (`mtls.Source`) per process, shared by server and client, and uses the registry only to advertise *which identity an instance has*, which tightens verification.

```go
import "github.com/rushteam/beauty/pkg/security/mtls"

// Hot-reloads when files change (works with Kubernetes Secret mounts); no restart needed
src, err := mtls.NewFileSource("/etc/tls/tls.crt", "/etc/tls/tls.key", "/etc/tls/ca.crt")
authz := mtls.AuthorizeMemberOf("prod.example.com") // trust only SPIFFE IDs in this trust domain

// Server: requires and verifies client certificates; automatically advertises
//   tls_mode=mtls and tls_identity=<SPIFFE ID in the certificate> in registry metadata
grpcServer := grpcserver.New(":9000", handler,
    grpcserver.WithMTLS(src, authz),
    grpcserver.WithAutoServiceDiscovery(registries),
)

// Client: same src; if the instance advertises tls_identity, the server certificate must match it
conn, err := grpcclient.Dial("etcd://127.0.0.1:2379/helloworld.Greeter",
    grpcclient.WithMTLS(src, authz))
```

Key points:

- **Identity, not hostname.** The registry returns IPs and the dial authority is the service name, neither of which is a good certificate name. Verification is "CA chain + `Authorizer`", ideally on a SPIFFE ID in the URI SAN (`spiffe://<trust-domain>/<path>`). Built-ins: `AuthorizeID`, `AuthorizeMemberOf`, `AuthorizeDNS` (for legacy DNS-SAN certificates), `AuthorizeAll`; any custom function works too.
- **The registry can only tighten, never widen.** The local `authz` always applies; an advertised identity only adds a stricter match, and a malformed one rejects the connection. The registry cannot make the client accept an identity outside `authz`, nor downgrade to plaintext.
- **Per-method authorization.** `grpcserver.WithPeerAuthorizer(fn)` checks the peer certificate per method and returns a detail-free `PermissionDenied`; handlers can read the caller via `grpcserver.PeerID(ctx)`. Note that `fn` also sees health-check methods.
- **HTTP works the same way.** `webserver.WithMTLS` also advertises `scheme=https`; the discovery HTTP client uses `resty.WithHTTPMTLS(src, authz)`, which always uses https (never falls back to plaintext for undeclared instances) and verifies each instance's advertised identity. Each expected identity gets its own connection pool, so a connection verified for identity A is never reused for a request expecting identity B.
- **Kubernetes.** Annotate the Service with `tls_mode` / `tls_identity`; the registry maps them to the same metadata keys. Without annotations only the local `authz` applies.
- **SPIRE and federation.** `source.MTLSSource()` in `contrib/spire` returns the same `mtls.Source`. When a source implements `mtls.TrustDomainSource`, the peer certificate is verified only against the CA of its SPIFFE ID's trust domain, so a federated CA cannot impersonate identities in your own domain.
- **Testing.** `pkg/security/mtls/mtlstest` provides an in-memory CA that issues SPIFFE certificates in one line.
- **Service mesh.** When a service mesh (Istio/Linkerd sidecar) already handles mTLS, keep the application on plaintext.

## Implementation Details

1. **Service discovery**: Uses gRPC's built-in `GetServiceInfo()` method to retrieve registered service information
2. **Information parsing**: Parses service name, method list, proto file info, and other metadata
3. **Service wrapping**: Creates an independent `ProtoServiceWrapper` instance for each protobuf service
4. **Batch registration**: Registers each service separately to all configured registries

## Comparison with the Traditional Approach

### Traditional Approach
```go
// Register the entire gRPC server as a single service
app := beauty.New(
    beauty.WithService(grpcServer),
    beauty.WithRegistry(etcdRegistry), // Register the entire server
)
```

### Auto Service Discovery Approach
```go
// Each protobuf service is registered as an independent service
app := beauty.New(
    beauty.WithService(grpcServer),
    // No global registration needed; auto service discovery handles it
)
```

## Notes

1. **Service names**: Uses protobuf-defined service names as registered service names
2. **Metadata merging**: Server-level metadata is merged with each service's metadata
3. **Error handling**: If service discovery fails, errors are logged but do not prevent server startup
4. **Performance impact**: Service discovery runs asynchronously and does not affect gRPC server startup performance

## Example Project

For a complete usage example, see `examples/grpc-service-discovery/main.go`.
