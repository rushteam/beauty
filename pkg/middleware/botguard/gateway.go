package botguard

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/netip"
	"regexp"
)

const (
	// GatewayJA4Header 携带入口采集的 TLS JA4。
	GatewayJA4Header = "X-TLS-JA4"
	// GatewayHTTP2Header 携带入口采集的 Akamai HTTP/2 指纹字符串。
	GatewayHTTP2Header = "X-HTTP2-Akamai"
)

// GatewayFingerprints 是当前请求的入口传输层风险信号。
type GatewayFingerprints struct {
	JA4   string
	HTTP2 string // 网关提供的原始指纹的 SHA-256 十六进制摘要。
}

var (
	ja4Value   = regexp.MustCompile(`^[tqd][a-z0-9]{2}[di][0-9]{4}[A-Za-z0-9]{2}_[0-9a-f]{12}_[0-9a-f]{12}$`)
	http2Value = regexp.MustCompile(`^[0-9:;]*\|[0-9]+\|[0-9:;,]*\|[masp,]+$`)
)

// WithTrustedGatewayFingerprints 信任指定 IP 或 CIDR 的直连代理写入的指纹。
// 直连代理必须覆盖或删除客户端提交的同名头，并在无法采集时省略这些头。
// 信任判断只使用 RemoteAddr。缺失、重复或格式错误的指纹留空。
func WithTrustedGatewayFingerprints(trusted ...string) (Option, error) {
	if len(trusted) == 0 {
		return nil, errors.New("botguard: gateway fingerprints need at least one trusted proxy")
	}
	prefixes, err := parseTrustedPeers(trusted)
	if err != nil {
		return nil, err
	}
	return func(o *options) {
		o.gatewayFingerprints = func(r *http.Request) GatewayFingerprints {
			peer, err := netip.ParseAddr(defaultClientIP(r))
			if err != nil || !containsPeer(prefixes, peer.Unmap()) {
				return GatewayFingerprints{}
			}
			fingerprints := GatewayFingerprints{JA4: gatewayHeader(r, GatewayJA4Header, ja4Value)}
			if value := gatewayHeader(r, GatewayHTTP2Header, http2Value); value != "" {
				sum := sha256.Sum256([]byte(value))
				fingerprints.HTTP2 = hex.EncodeToString(sum[:])
			}
			return fingerprints
		}
	}, nil
}

func gatewayHeader(r *http.Request, name string, pattern *regexp.Regexp) string {
	values := r.Header.Values(name)
	if len(values) == 1 && len(values[0]) <= 1024 && pattern.MatchString(values[0]) {
		return values[0]
	}
	return ""
}

func (g *Guard) addGatewayFingerprints(r *http.Request, signals *Signals) {
	if read := g.o.gatewayFingerprints; read != nil {
		signals.Gateway = read(r)
	}
}
