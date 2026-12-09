module github.com/rushteam/beauty/contrib/mcpagent

go 1.26.0

toolchain go1.26.11

require (
	github.com/modelcontextprotocol/go-sdk v1.9.1-0.20261201105409-723d70e80d81
	github.com/rushteam/beauty/contrib/llm v0.8.6
	github.com/rushteam/beauty/contrib/mcp v0.8.6
)

require (
	github.com/google/jsonschema-go v0.4.3 // indirect
	github.com/segmentio/asm v1.1.3 // indirect
	github.com/segmentio/encoding v0.5.4 // indirect
	github.com/yosida95/uritemplate/v3 v3.0.2 // indirect
	golang.org/x/oauth2 v0.36.0 // indirect
	golang.org/x/sync v0.22.0 // indirect
	golang.org/x/sys v0.46.0 // indirect
	golang.org/x/time v0.15.0 // indirect
)

// 本仓联调指向本地模块。业务方 go get 已发版 tag 时 replace 会被忽略,只看 require 的版本;
// 发版前把 require 升到对应已发布 tag(不必删除 replace,对下游无影响)。
replace github.com/rushteam/beauty/contrib/llm => ../llm

replace github.com/rushteam/beauty/contrib/mcp => ../mcp

replace github.com/rushteam/beauty => ../../
