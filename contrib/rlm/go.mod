module github.com/rushteam/beauty/contrib/rlm

go 1.26.0

toolchain go1.26.11

require (
	github.com/dop251/goja v0.0.0-20261116234614-2eded47d7035
	github.com/rushteam/beauty/contrib/llm v1.14.0
)

require (
	github.com/dlclark/regexp2/v2 v2.11.0 // indirect
	github.com/go-sourcemap/sourcemap v2.1.3+incompatible // indirect
	github.com/google/pprof v0.0.0-20230207041349-798e818bf904 // indirect
	golang.org/x/text v0.43.0 // indirect
)

replace github.com/rushteam/beauty/contrib/llm => ../llm
