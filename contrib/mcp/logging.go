package mcp

import (
	"context"
	"log/slog"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// LoggingMiddleware 返回 SDK 接收中间件,每个请求结束后记一条 "mcp request" 日志:
// 方法、目标(工具名 / 资源 URI / 提示名)、耗时、调用者(TokenInfo.UserID)和错误。
// 不记录参数和结果,避免把用户数据写进日志。通知类方法记为 Debug,失败的请求和
// IsError 的工具结果记为 Warn。
//
//	srv.AddReceivingMiddleware(mcp.LoggingMiddleware(slog.Default()))
func LoggingMiddleware(l *slog.Logger) sdk.Middleware {
	return func(next sdk.MethodHandler) sdk.MethodHandler {
		return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
			start := time.Now()
			result, err := next(ctx, method, req)
			level := slog.LevelInfo
			if strings.HasPrefix(method, "notifications/") {
				level = slog.LevelDebug
			}
			attrs := []slog.Attr{slog.String("method", method), slog.Duration("duration", time.Since(start))}
			if target, ok := requestTarget(req); ok {
				attrs = append(attrs, slog.String("target", target))
			}
			if extra := req.GetExtra(); extra != nil && extra.TokenInfo != nil && extra.TokenInfo.UserID != "" {
				attrs = append(attrs, slog.String("user", extra.TokenInfo.UserID))
			}
			if err != nil {
				level = slog.LevelWarn
				attrs = append(attrs, slog.String("error", err.Error()))
			} else if r, ok := result.(*sdk.CallToolResult); ok && r.IsError {
				level = slog.LevelWarn
				attrs = append(attrs, slog.Bool("tool_error", true))
			}
			l.LogAttrs(ctx, level, "mcp request", attrs...)
			return result, err
		}
	}
}

func requestTarget(req sdk.Request) (string, bool) {
	switch p := req.GetParams().(type) {
	case *sdk.CallToolParamsRaw:
		return p.Name, true
	case *sdk.ReadResourceParams:
		return p.URI, true
	case *sdk.GetPromptParams:
		return p.Name, true
	}
	return "", false
}
