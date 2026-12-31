package mcp

import (
	"context"
	"encoding/json"
)

// AddControlTool 显式绑定单个方法，call 可直接接 control.Registry.Call。
// 由服务端认证中间件提供主体，方法权限仍由 call 检查。仅导出可公开描述的工具。
// 原始 SDK handler 不校验 JSON Schema，业务字段由控制方法校验。
func AddControlTool(s *Server, tool Tool, call func(context.Context, string, json.RawMessage) (json.RawMessage, error)) {
	name := tool.Name
	if tool.InputSchema == nil {
		tool.InputSchema = map[string]any{"type": "object"}
	}
	s.AddTool(&tool, func(ctx context.Context, req *CallToolRequest) (*CallToolResult, error) {
		args := req.Params.Arguments
		if len(args) == 0 {
			args = json.RawMessage("{}")
		}
		out, err := call(ctx, name, args)
		if err != nil || !json.Valid(out) {
			result := Text("control call failed")
			result.IsError = true
			return result, nil
		}
		return Text(string(out)), nil
	})
}
