package botguard

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// RateLimit 是一个固定窗口的频控维度。用于业务请求时，超限只写入 Signals
// （RateExceeded / RateLimited），由规则决定挑战还是拦截；用于令牌签发时直接返回 429。
//
// 计数依赖 kvstore.Store.Incr。存储出错时该维度本次不计数（放行），
// 防重放的 Nonce 校验不受影响，存储出错时仍拒绝请求。
type RateLimit struct {
	// Name 维度名，1~32 位小写字母、数字、_ 或 -，写入 Signals.RateExceeded。
	Name   string
	Limit  int64
	Window time.Duration
	// Key 返回计数键，空串表示本次跳过该维度。
	// 签发令牌时 Signals 只有 IP、Fingerprint、UserAgent，TokenID 为空。
	Key func(r *http.Request, s *Signals) string
}

// PerToken 按令牌计数。令牌由服务端签发，攻击者想绕过只能频繁换令牌，
// 因此应与 PerIP 和令牌签发限流一起用。
func PerToken(limit int64, window time.Duration) RateLimit {
	return RateLimit{Name: "token", Limit: limit, Window: window,
		Key: func(_ *http.Request, s *Signals) string { return s.TokenID }}
}

// PerIP 按客户端 IP 计数。反向代理后必须配 WithClientIP，否则所有请求共用网关地址。
// 运营商级 NAT 下大量用户共用出口 IP，上限不宜过低。
func PerIP(limit int64, window time.Duration) RateLimit {
	return RateLimit{Name: "ip", Limit: limit, Window: window,
		Key: func(_ *http.Request, s *Signals) string { return s.IP }}
}

// PerFingerprint 按 SDK 上报的设备指纹计数。指纹由客户端提供，可以随意更换，只适合作辅助维度。
func PerFingerprint(limit int64, window time.Duration) RateLimit {
	return RateLimit{Name: "fingerprint", Limit: limit, Window: window,
		Key: func(_ *http.Request, s *Signals) string { return s.Fingerprint }}
}

// DefaultRateLimits 业务请求的默认频控：每令牌 120 次/分钟，每 IP 600 次/分钟。
func DefaultRateLimits() []RateLimit {
	return []RateLimit{PerToken(120, time.Minute), PerIP(600, time.Minute)}
}

// DefaultIssueRateLimits 令牌签发的默认频控：每 IP 60 次/分钟。
func DefaultIssueRateLimits() []RateLimit {
	return []RateLimit{PerIP(60, time.Minute)}
}

func validateRateLimits(limits []RateLimit) error {
	seen := make(map[string]bool, len(limits))
	for _, l := range limits {
		if !validName(l.Name) {
			return fmt.Errorf("botguard: invalid rate limit name %q", l.Name)
		}
		if seen[l.Name] {
			return fmt.Errorf("botguard: duplicate rate limit %q", l.Name)
		}
		seen[l.Name] = true
		if l.Limit <= 0 || l.Window <= 0 || l.Key == nil {
			return fmt.Errorf("botguard: rate limit %q needs positive Limit, Window and a Key", l.Name)
		}
	}
	return nil
}

func validName(name string) bool {
	if len(name) < 1 || len(name) > 32 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

// applyRateLimits 逐个维度计数，超限的维度名写入 s.RateExceeded，返回超限维度中最长的窗口。
// scope 区分业务请求与令牌签发的计数空间。
func (g *Guard) applyRateLimits(ctx context.Context, r *http.Request, s *Signals, limits []RateLimit, scope string, now time.Time) time.Duration {
	var retry time.Duration
	for _, l := range limits {
		key := l.Key(r, s)
		if key == "" {
			continue
		}
		bucket := strconv.FormatInt(now.UnixNano()/int64(l.Window), 10)
		n, err := g.store.Incr(ctx, "bg:"+scope+":"+l.Name+":"+key+":"+bucket, 1, 2*l.Window)
		if err != nil {
			continue
		}
		if s.RateCounts == nil {
			s.RateCounts = make(map[string]int64, len(limits))
		}
		s.RateCounts[l.Name] = n
		if n > l.Limit {
			s.RateExceeded = append(s.RateExceeded, l.Name)
			s.RateLimited = true
			retry = max(retry, l.Window)
		}
	}
	return retry
}
