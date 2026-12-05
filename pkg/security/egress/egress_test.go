package egress_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rushteam/beauty/pkg/security/egress"
)

func TestIsPublic(t *testing.T) {
	cases := map[string]bool{
		"8.8.8.8":              true,
		"1.1.1.1":              true,
		"2606:4700::1111":      true,
		"127.0.0.1":            false,
		"10.1.2.3":             false,
		"172.16.0.1":           false,
		"192.168.1.1":          false,
		"169.254.169.254":      false, // 云元数据
		"100.100.100.200":      false, // 阿里云元数据(CGNAT 段)
		"0.0.0.0":              false,
		"255.255.255.255":      false,
		"224.0.0.1":            false,
		"198.18.0.1":           false,
		"::1":                  false,
		"::":                   false,
		"fe80::1":              false,
		"fd00:ec2::254":        false, // AWS IPv6 元数据
		"::ffff:127.0.0.1":     false, // IPv4 映射
		"::ffff:8.8.8.8":       true,
		"64:ff9b::a00:1":       false, // NAT64 → 10.0.0.1
		"2002:a00:1::1":        false, // 6to4 → 10.0.0.1
		"2001:0:4136:e378::1":  false, // Teredo
		"2001:db8::1":          false,
		"ff02::1":              false,
		"fe80::1%eth0":         false,
		"2400:3200::1":         true,
		"240e:e9:6002::1":      true,
		"203.0.113.9":          false,
		"192.0.2.1":            false,
		"100.64.0.1":           false,
		"11.0.0.1":             true,
		"172.32.0.1":           true,
		"192.169.0.1":          true,
		"fec0::1":              false,
		"3fff::1":              false,
		"2001:2::1":            false,
		"100::1":               false,
		"64:ff9b:1::1":         false,
		"192.0.0.9":            false,
		"240.0.0.1":            false,
		"2001:4860:4860::8888": true,
	}
	for s, want := range cases {
		if got := egress.IsPublic(netip.MustParseAddr(s)); got != want {
			t.Errorf("IsPublic(%s) = %v, want %v", s, got, want)
		}
	}
}

func TestCheckAllowAndPorts(t *testing.T) {
	g := egress.New(egress.WithAllowCIDRs(netip.MustParsePrefix("10.8.1.9/16")), egress.WithPorts(443))
	if err := g.Check(netip.MustParseAddrPort("10.8.200.1:443")); err != nil {
		t.Fatalf("放行段应允许: %v", err)
	}
	if err := g.Check(netip.MustParseAddrPort("[::ffff:10.8.0.1]:443")); err != nil {
		t.Fatalf("IPv4 映射地址应按 IPv4 匹配放行段: %v", err)
	}
	for _, s := range []string{"10.9.0.1:443", "10.8.0.1:80", "8.8.8.8:22"} {
		if err := g.Check(netip.MustParseAddrPort(s)); !errors.Is(err, egress.ErrBlocked) {
			t.Fatalf("Check(%s) = %v, want ErrBlocked", s, err)
		}
	}
	if err := g.Check(netip.MustParseAddrPort("8.8.8.8:443")); err != nil {
		t.Fatalf("公网 443 应允许: %v", err)
	}
	if err := g.Control("unix", "/tmp/x.sock", nil); !errors.Is(err, egress.ErrBlocked) {
		t.Fatalf("非 TCP/UDP 应拒绝, got %v", err)
	}
}

func TestClientBlocksLoopbackAfterResolve(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)

	c := egress.New().Client(5 * time.Second)
	// 主机名本身不含 IP,只有解析后的实际连接地址能暴露它指向环回。
	_, err := c.Get("http://localhost:" + u.Port())
	if !errors.Is(err, egress.ErrBlocked) {
		t.Fatalf("want ErrBlocked, got %v", err)
	}

	allowed := egress.New(egress.WithAllowCIDRs(netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128"))).Client(5 * time.Second)
	resp, err := allowed.Get(srv.URL)
	if err != nil {
		t.Fatalf("放行后应可访问: %v", err)
	}
	resp.Body.Close()
}

func TestClientChecksEveryRedirectHop(t *testing.T) {
	internal := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer internal.Close()
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, internal.URL, http.StatusFound)
	}))
	defer front.Close()
	fu, _ := url.Parse(front.URL)
	port, _ := strconv.Atoi(fu.Port())

	g := egress.New(egress.WithAllowCIDRs(netip.MustParsePrefix("127.0.0.0/8")), egress.WithPorts(uint16(port)))
	_, err := g.Client(5 * time.Second).Get(front.URL)
	if !errors.Is(err, egress.ErrBlocked) || !strings.Contains(err.Error(), "port") {
		t.Fatalf("重定向到未放行端口应被拒绝, got %v", err)
	}
}

func TestTransportIgnoresProxy(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	if egress.New().Transport().Proxy != nil {
		t.Fatal("Transport 不应走代理")
	}
}
