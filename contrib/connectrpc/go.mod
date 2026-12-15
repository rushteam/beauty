module github.com/rushteam/beauty/contrib/connectrpc

go 1.26.10

toolchain go1.26.11

require (
	connectrpc.com/grpchealth v1.5.0
	github.com/rushteam/beauty v0.7.3
	go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp v0.70.0
)

require (
	connectrpc.com/connect v1.18.1 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/felixge/httpsnoop v1.1.0 // indirect
	github.com/go-logr/logr v1.4.4 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/gofrs/uuid/v5 v5.3.2 // indirect
	go.opentelemetry.io/auto/sdk v1.2.1 // indirect
	go.opentelemetry.io/otel v1.47.0 // indirect
	go.opentelemetry.io/otel/log v1.47.0 // indirect
	go.opentelemetry.io/otel/metric v1.47.0 // indirect
	go.opentelemetry.io/otel/trace v1.47.0 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
)

replace github.com/rushteam/beauty => ../../
