package botguard

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// TrustedProxyIP 返回用于 WithClientIP 的客户端 IP 提取函数。
//
// 只有直连地址属于 trusted 时才读取 header：从右往左跳过可信代理，取第一个不可信地址，
// 客户端在最左边伪造的地址不会被采用。直连地址不可信时直接返回直连地址。
// header 为空时用 X-Forwarded-For；也可传 "X-Real-IP" 等单值头。
// trusted 接受 CIDR（10.0.0.0/8）或单个 IP。
func TrustedProxyIP(header string, trusted ...string) (func(*http.Request) string, error) {
	if header == "" {
		header = "X-Forwarded-For"
	}
	if len(trusted) == 0 {
		return nil, fmt.Errorf("botguard: TrustedProxyIP needs at least one trusted proxy")
	}
	prefixes, err := parseTrustedPeers(trusted)
	if err != nil {
		return nil, err
	}

	return func(r *http.Request) string {
		remote := defaultClientIP(r)
		ra, err := netip.ParseAddr(remote)
		if err != nil || !containsPeer(prefixes, ra.Unmap()) {
			return remote
		}
		var hops []string
		for _, v := range r.Header.Values(header) {
			hops = append(hops, strings.Split(v, ",")...)
		}
		client := ra.Unmap()
		for i := len(hops) - 1; i >= 0; i-- {
			a, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
			if err != nil {
				break
			}
			client = a.Unmap()
			if !containsPeer(prefixes, client) {
				break
			}
		}
		return client.String()
	}, nil
}

func parseTrustedPeers(trusted []string) ([]netip.Prefix, error) {
	prefixes := make([]netip.Prefix, 0, len(trusted))
	for _, t := range trusted {
		t = strings.TrimSpace(t)
		if p, err := netip.ParsePrefix(t); err == nil {
			prefixes = append(prefixes, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(t)
		if err != nil {
			return nil, fmt.Errorf("botguard: invalid trusted proxy %q", t)
		}
		a = a.Unmap()
		prefixes = append(prefixes, netip.PrefixFrom(a, a.BitLen()))
	}
	return prefixes, nil
}

func containsPeer(prefixes []netip.Prefix, addr netip.Addr) bool {
	for _, prefix := range prefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func defaultClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
