module github.com/rushteam/beauty/contrib/memoryvector

go 1.26.0

toolchain go1.26.11

require (
	github.com/rushteam/beauty/contrib/llm v0.8.6
	github.com/rushteam/beauty/contrib/vector v0.8.6
)

// 本仓联调指向本地模块。业务方 go get 已发版 tag 时 replace 会被忽略,只看 require 的版本;
// 发版前把 require 升到含 memory.Item.Score 的 llm tag。
replace github.com/rushteam/beauty/contrib/llm => ../llm

replace github.com/rushteam/beauty/contrib/vector => ../vector

replace github.com/rushteam/beauty => ../../
