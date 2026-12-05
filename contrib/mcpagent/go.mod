module github.com/rushteam/beauty/contrib/mcpagent

go 1.26.0

toolchain go1.26.11

require (
	github.com/modelcontextprotocol/go-sdk v1.6.1
	github.com/rushteam/beauty/contrib/llm v0.8.6
	github.com/rushteam/beauty/contrib/mcp v0.8.6
)

require (
	github.com/google/jsonschema-go v0.4.3 // indirect
	github.com/segmentio/asm v1.1.3 // indirect
	github.com/segmentio/encoding v0.5.4 // indirect
	github.com/yosida95/uritemplate/v3 v3.0.2 // indirect
	golang.org/x/oauth2 v0.35.0 // indirect
	golang.org/x/sys v0.44.0 // indirect
)

// 本地联调:桥接同时用到 llm(含未发版的 llm/agent 与工具调用)与 mcp。
// 发布前请去掉 replace,并把 require 指向已发布的 tag。

replace github.com/rushteam/beauty => ../../
