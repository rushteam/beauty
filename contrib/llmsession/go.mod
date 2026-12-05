module github.com/rushteam/beauty/contrib/llmsession

go 1.26.0

toolchain go1.26.11

require (
	github.com/redis/go-redis/v9 v9.21.0
	github.com/rushteam/beauty/contrib/llm v1.5.0
	modernc.org/sqlite v1.54.0
)

require (
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/dustin/go-humanize v1.0.1 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/mattn/go-isatty v0.0.20 // indirect
	github.com/ncruces/go-strftime v1.0.0 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	go.uber.org/atomic v1.11.0 // indirect
	golang.org/x/sys v0.46.0 // indirect
	modernc.org/libc v1.74.1 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.11.0 // indirect
)

// 会话字段(runs / usage)在 llm 模块里。未发版前指向本地模块;发布后去掉这行。
replace github.com/rushteam/beauty/contrib/llm => ../llm

replace github.com/rushteam/beauty => ../../
