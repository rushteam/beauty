package mcp

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Introspection 是一次令牌内省的结果,字段语义对应 RFC 7662。
type Introspection struct {
	Active    bool
	Subject   string
	Scopes    []string
	ExpiresAt time.Time
	Issuer    string
	Audience  []string
	// Extra 原样放进 TokenInfo.Extra,供工具读取授权服务返回的其它属性。
	Extra map[string]any
}

// Introspector 向授权服务查询 token 状态。token 无效、吊销或过期时返回 Active=false;
// 只有查询本身失败(网络、后端故障)才返回 error。后端是 RFC 7662 HTTP 端点还是内部 RPC 由使用方决定。
type Introspector func(ctx context.Context, token string) (*Introspection, error)

// IntrospectionOptions 配置 IntrospectionVerifier。
type IntrospectionOptions struct {
	// Issuer 非空时要求内省结果的 Issuer 与之相等。
	Issuer string
	// Audience 非空时要求内省结果的 Audience 包含它,通常为 Resource.URL。
	Audience string
	// Timeout 是单次内省的超时,默认 2s。
	Timeout time.Duration
	// OnError 在内省失败时回调,用于记录日志或指标;错误详情不会返回给客户端。
	OnError func(ctx context.Context, err error)
}

// ErrIntrospectionUnavailable 表示内省请求失败,RequireBearerToken 会返回 500。
var ErrIntrospectionUnavailable = errors.New("mcp: token introspection unavailable")

// IntrospectionVerifier 把 Introspector 适配成 TokenVerifier。要求 token 处于活动状态、
// 带非空 subject 和未到期的过期时间,并按 opts 校验 issuer 与 audience;不满足时返回
// ErrInvalidToken(401)。scope 由 RequireBearerToken / Resource.Scopes 校验(403)。
func IntrospectionVerifier(introspect Introspector, opts IntrospectionOptions) TokenVerifier {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	return func(ctx context.Context, token string, _ *http.Request) (*TokenInfo, error) {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		result, err := introspect(ctx, token)
		if err != nil {
			if opts.OnError != nil {
				opts.OnError(ctx, err)
			}
			return nil, ErrIntrospectionUnavailable
		}
		if result == nil || !result.Active || strings.TrimSpace(result.Subject) == "" ||
			!result.ExpiresAt.After(time.Now()) ||
			(opts.Issuer != "" && result.Issuer != opts.Issuer) ||
			(opts.Audience != "" && !slices.Contains(result.Audience, opts.Audience)) {
			return nil, ErrInvalidToken
		}
		return &TokenInfo{
			UserID:     result.Subject,
			Scopes:     result.Scopes,
			Expiration: result.ExpiresAt,
			Extra:      result.Extra,
		}, nil
	}
}
