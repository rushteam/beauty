module github.com/rushteam/beauty/contrib/wasmopa

go 1.26.10

toolchain go1.26.11

require (
	github.com/rushteam/beauty v0.8.6
	github.com/tetratelabs/wazero v1.12.0
)

require (
	golang.org/x/net v0.62.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260928230214-8a89bd6388cc // indirect
	google.golang.org/grpc v1.83.2 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
)

// 本地联调。发布前去掉 replace。

replace github.com/rushteam/beauty => ../../
