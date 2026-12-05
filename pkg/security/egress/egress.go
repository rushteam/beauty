// Package egress 约束服务向"用户配置的地址"发起的出站连接,防御 SSRF。
//
// 解决的问题:Webhook 回调、自定义 LLM/MCP 地址、Git 托管地址、图片抓取等场景里,
// URL 由用户填写。只校验 URL 里的主机名不够:主机名可以解析到 127.0.0.1、
// 169.254.169.254(云元数据)或内网段,也可以先解析到公网地址通过校验、
// 真正连接时再解析到内网(DNS rebinding)。
//
// 核心机制:
//   - 在 net.Dialer.Control 里检查"真正要连接的 IP",即 DNS 解析之后、connect 之前,
//     对每一次连接(包括每一跳重定向)都生效,DNS rebinding 无从下手;
//   - 默认只允许公网单播地址:拒绝环回、私网、链路本地(含云元数据)、CGNAT、组播、
//     文档/基准测试保留段,以及可内嵌 IPv4 的 NAT64/6to4/Teredo 段;IPv4 映射的 IPv6
//     地址按 IPv4 判断;
//   - 运维可用 WithAllowCIDRs 放行特定内网段(如自建 GitLab),用 WithPorts 限定端口;
//   - Transport 不走代理:代理会替客户端去连接,检查就落在代理地址上而失去意义。
//
// Guard 构造后不可变,并发安全。
//
// 用法:
//
//	g := egress.New(egress.WithAllowCIDRs(netip.MustParsePrefix("10.8.0.0/16")))
//	client := g.Client(10 * time.Second)
//	resp, err := client.Get(userURL) // 连接到非公网地址时 errors.Is(err, egress.ErrBlocked)
//
// 接入点(以下组件都保留错误链,被拒绝时 errors.Is(err, ErrBlocked) 成立):
//
//	resty.NewHTTPClient(resty.WithEgress(g))              // 拒绝不会被重试
//	webhook.New(webhook.WithHTTPClient(g.Client(0)))        // 用户填写的回调地址,沿用 webhook 的超时
//	openai.New(key, openai.WithBaseURL(u), openai.WithHTTPClient(g.Client(0))) // 租户自定义模型网关,anthropic/gemini/bedrock 同理
//	mcp.DialHTTP(ctx, name, u, mcp.WithHTTPClient(g.Client(0)))                // 用户配置的 MCP 服务
//	jsvm.WithHTTPClient(resty.NewHTTPClient(resty.WithEgress(g)))             // 脚本发起的 HTTP
//
// 流式接口(LLM SSE、MCP)应传 Client(0) 不设整体超时,用 ctx 控制时长。
package egress

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"syscall"
	"time"
)

// ErrBlocked 表示目标地址不在出站策略允许范围内。
var ErrBlocked = errors.New("egress: destination blocked")

// nonPublic 是 netip.Addr 方法(IsLoopback/IsPrivate/IsLinkLocalUnicast/组播等)之外,
// 仍不应从公网访问的地址段。
var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // "本网络"
	netip.MustParsePrefix("100.64.0.0/10"),   // CGNAT 共享地址(含阿里云元数据 100.100.100.200)
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF 协议分配
	netip.MustParsePrefix("192.0.2.0/24"),    // 文档 TEST-NET-1
	netip.MustParsePrefix("198.18.0.0/15"),   // 基准测试
	netip.MustParsePrefix("198.51.100.0/24"), // 文档 TEST-NET-2
	netip.MustParsePrefix("203.0.113.0/24"),  // 文档 TEST-NET-3
	netip.MustParsePrefix("240.0.0.0/4"),     // 保留
	netip.MustParsePrefix("64:ff9b::/96"),    // NAT64,可映射到内网 IPv4
	netip.MustParsePrefix("64:ff9b:1::/48"),  // 本地 NAT64
	netip.MustParsePrefix("100::/64"),        // 丢弃前缀
	netip.MustParsePrefix("2001::/32"),       // Teredo,内嵌 IPv4
	netip.MustParsePrefix("2001:2::/48"),     // 基准测试
	netip.MustParsePrefix("2001:db8::/32"),   // 文档
	netip.MustParsePrefix("3fff::/20"),       // 文档(RFC 9637)
	netip.MustParsePrefix("2002::/16"),       // 6to4,内嵌 IPv4
	netip.MustParsePrefix("fec0::/10"),       // 已废弃的站点本地
}

// IsPublic 报告 ip 是否为可从公网访问的单播地址。IPv4 映射的 IPv6 地址按 IPv4 判断。
func IsPublic(ip netip.Addr) bool {
	ip = ip.Unmap().WithZone("")
	if !ip.IsValid() || !ip.IsGlobalUnicast() ||
		ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
		return false
	}
	for _, p := range nonPublic {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// Guard 是一份出站策略。零值不可用,用 New 构造。
type Guard struct {
	allow       []netip.Prefix
	ports       []uint16
	dialTimeout time.Duration
}

// Option 配置 Guard。
type Option func(*Guard)

// WithAllowCIDRs 放行非公网地址段(如自建 GitLab 所在的 10.8.0.0/16)。
// 放行段内的地址无论是否公网都允许。
func WithAllowCIDRs(prefixes ...netip.Prefix) Option {
	return func(g *Guard) {
		for _, p := range prefixes {
			g.allow = append(g.allow, p.Masked())
		}
	}
}

// WithPorts 只允许连接这些端口;不设置则不限端口。
func WithPorts(ports ...uint16) Option {
	return func(g *Guard) { g.ports = append(g.ports, ports...) }
}

// WithDialTimeout 设置建连超时,默认 10s。
func WithDialTimeout(d time.Duration) Option {
	return func(g *Guard) { g.dialTimeout = d }
}

// New 创建出站策略。
func New(opts ...Option) *Guard {
	g := &Guard{dialTimeout: 10 * time.Second}
	for _, o := range opts {
		o(g)
	}
	return g
}

// Check 判断是否允许连接 addr。
func (g *Guard) Check(addr netip.AddrPort) error {
	ip := addr.Addr().Unmap().WithZone("")
	if len(g.ports) > 0 && !slices.Contains(g.ports, addr.Port()) {
		return fmt.Errorf("%w: port %d not allowed", ErrBlocked, addr.Port())
	}
	for _, p := range g.allow {
		if p.Contains(ip) {
			return nil
		}
	}
	if !IsPublic(ip) {
		return fmt.Errorf("%w: %s is not a public address", ErrBlocked, ip)
	}
	return nil
}

// Control 可直接用作 net.Dialer.Control:在 DNS 解析之后、connect 之前检查目标地址。
func (g *Guard) Control(network, address string, _ syscall.RawConn) error {
	switch network {
	case "tcp", "tcp4", "tcp6", "udp", "udp4", "udp6":
	default:
		return fmt.Errorf("%w: network %q not allowed", ErrBlocked, network)
	}
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrBlocked, err)
	}
	return g.Check(ap)
}

// Dialer 返回带检查的 net.Dialer。
func (g *Guard) Dialer() *net.Dialer {
	return &net.Dialer{Timeout: g.dialTimeout, KeepAlive: 30 * time.Second, Control: g.Control}
}

// DialContext 以出站策略建立连接,可赋给 http.Transport.DialContext 等。
func (g *Guard) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return g.Dialer().DialContext(ctx, network, address)
}

// Transport 返回受策略约束的 http.Transport。它不读取代理环境变量:
// 经代理时真正去连接目标的是代理,检查就失去了意义。
func (g *Guard) Transport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	t.DialContext = g.DialContext
	t.DialTLSContext = nil
	return t
}

// Client 返回受策略约束的 http.Client。重定向的每一跳同样经过检查。
func (g *Guard) Client(timeout time.Duration) *http.Client {
	return &http.Client{Transport: g.Transport(), Timeout: timeout}
}
