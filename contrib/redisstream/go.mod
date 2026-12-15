module github.com/rushteam/beauty/contrib/redisstream

go 1.26.10

toolchain go1.26.11

require (
	github.com/alicebob/miniredis/v2 v2.38.0
	github.com/redis/go-redis/v9 v9.21.0
	github.com/rushteam/beauty v0.7.5
)

require (
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/yuin/gopher-lua v1.1.1 // indirect
	go.uber.org/atomic v1.11.0 // indirect
)

replace github.com/rushteam/beauty => ../../
