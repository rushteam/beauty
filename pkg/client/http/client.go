package resty

import (
	"net/http"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	mwcb "github.com/rushteam/beauty/pkg/middleware/circuitbreaker"
	"github.com/rushteam/beauty/pkg/resilience/backoff"
	"github.com/rushteam/beauty/pkg/security/egress"
)

const defaultTimeout = 30 * time.Second

// NewHTTPClient 返回一个带 OTel trace 传播的标准 *http.Client。
// 默认超时 30s，防止下游无响应时 goroutine 永久挂起。
//
// 用法：
//
//	client := resty.NewHTTPClient()
//	req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
//	resp, err := client.Do(req)
//
//	// 自定义超时
//	client := resty.NewHTTPClient(resty.WithTimeout(10 * time.Second))
func NewHTTPClient(opts ...ClientOption) *http.Client {
	cfg := clientConfig{timeout: defaultTimeout}
	for _, o := range opts {
		o(&cfg)
	}
	// 传输链(外→内):缓存 → 熔断 → 重试 → otel → base。
	// 缓存在最外:命中时跳过熔断/重试(无网络开销);熔断在缓存之内:只统计实际下游请求;
	// otel 在最内:每次实际尝试各自成 span。
	base := cfg.base
	if base == nil {
		base = http.DefaultTransport
	}
	var rt http.RoundTripper = otelhttp.NewTransport(base, cfg.otelOpts...)
	if cfg.retry != nil {
		retryable := cfg.retryable
		if retryable == nil {
			retryable = DefaultRetryable
		}
		rt = &retryTransport{base: rt, policy: cfg.retry, retryable: retryable}
	}
	if cfg.breaker != nil {
		rt = mwcb.HTTPClientMiddleware(cfg.breaker)(rt)
	}
	if cfg.cacheStore != nil {
		rt = NewCacheTransport(rt, cfg.cacheStore, cfg.cacheOpts...)
	}
	return &http.Client{Timeout: cfg.timeout, Transport: rt}
}

type clientConfig struct {
	timeout    time.Duration
	base       http.RoundTripper
	otelOpts   []otelhttp.Option
	retry      *backoff.Policy
	retryable  RetryableFunc
	breaker    *mwcb.CircuitBreaker
	cacheStore HTTPCacheStore
	cacheOpts  []CacheTransportOption
}

// ClientOption 配置 NewHTTPClient 的选项。
type ClientOption func(*clientConfig)

// WithTimeout 覆盖默认超时时间（默认 30s）。传 0 表示不设超时。
func WithTimeout(d time.Duration) ClientOption {
	return func(c *clientConfig) {
		c.timeout = d
	}
}

// WithBaseTransport 设置最内层 RoundTripper(默认 http.DefaultTransport)。
// 适合注入自定义 TLS / mTLS(如 SPIFFE SVID)或自定义连接池;外层仍会包 otel/重试/熔断/缓存。
func WithBaseTransport(rt http.RoundTripper) ClientOption {
	return func(c *clientConfig) {
		c.base = rt
	}
}

// WithEgress 用出站策略约束连接目标(防 SSRF),适合请求用户填写的 URL(回调、抓取、自定义上游)。
// 等价于 WithBaseTransport(g.Transport()),两者互相覆盖,以后设置的为准;被拒绝时
// errors.Is(err, egress.ErrBlocked),且不会被重试。
func WithEgress(g *egress.Guard) ClientOption {
	return func(c *clientConfig) { c.base = g.Transport() }
}

// WithOtelOption 透传 otelhttp 选项（如自定义 span name、filter 等）。
func WithOtelOption(opts ...otelhttp.Option) ClientOption {
	return func(c *clientConfig) {
		c.otelOpts = append(c.otelOpts, opts...)
	}
}

// WithRetry 开启请求重试:按 backoff.Policy 退避,默认只重试幂等方法的瞬时失败
// (网络错误 / 429 / 502 / 503 / 504),遵守 Retry-After,请求体自动重放。
// 用 backoff.New(backoff.WithMaxRetries(n), ...) 构造 policy。
func WithRetry(policy *backoff.Policy) ClientOption {
	return func(c *clientConfig) { c.retry = policy }
}

// WithRetryable 自定义重试判定(覆盖 DefaultRetryable),需配合 WithRetry。
// 例如让某个已知幂等的 POST 也参与重试。
func WithRetryable(fn RetryableFunc) ClientOption {
	return func(c *clientConfig) { c.retryable = fn }
}

// WithCircuitBreaker 接入请求级熔断(pkg/middleware/circuitbreaker):熔断打开时直接短路,
// 保护下游、快速失败。用 circuitbreaker.NewCircuitBreaker / GetCircuitBreaker 构造。
func WithCircuitBreaker(cb *mwcb.CircuitBreaker) ClientOption {
	return func(c *clientConfig) { c.breaker = cb }
}

// WithCache 开启 HTTP 响应缓存。缓存在传输链最外层:命中时跳过熔断/重试/OTel,
// 零网络开销;未命中走完整链路后存入缓存。默认仅缓存 GET、遵守 Cache-Control。
func WithCache(store HTTPCacheStore, opts ...CacheTransportOption) ClientOption {
	return func(c *clientConfig) {
		c.cacheStore = store
		c.cacheOpts = opts
	}
}
