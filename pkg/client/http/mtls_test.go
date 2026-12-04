package resty_test

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"testing"
	"time"

	httpclient "github.com/rushteam/beauty/pkg/client/http"
	"github.com/rushteam/beauty/pkg/security/mtls"
	"github.com/rushteam/beauty/pkg/security/mtls/mtlstest"
	"github.com/rushteam/beauty/pkg/service/discover"
	"github.com/rushteam/beauty/pkg/service/webserver"
)

const (
	mtlsTD      = "prod.example.com"
	mtlsUserID  = "spiffe://prod.example.com/svc/user"
	mtlsOrderID = "spiffe://prod.example.com/svc/order"
)

// startMTLSWebServer 启动启用 mTLS 的 webserver,handler 回显调用方 SPIFFE ID 与协议版本。
func startMTLSWebServer(t *testing.T, src mtls.Source) discover.ServiceInfo {
	t.Helper()
	mux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _ := webserver.PeerID(r)
		fmt.Fprintf(w, "%s %s", id, r.Proto)
	})
	s := webserver.New("127.0.0.1:0", mux, webserver.WithMTLS(src, mtls.AuthorizeMemberOf(mtlsTD)))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.Start(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	<-s.Ready()
	return discover.ServiceInfo{ID: s.Addr(), Name: "user", Addr: s.Addr(), Metadata: maps.Clone(s.Metadata())}
}

func newMTLSDiscoveryClient(t *testing.T, disc discover.Discovery, src mtls.Source, authz mtls.Authorizer) *httpclient.ServiceDiscoveryHTTPClient {
	t.Helper()
	c := httpclient.NewServiceDiscoveryHTTPClient(disc, "user",
		httpclient.WithHTTPMTLS(src, authz),
		httpclient.WithHTTPMaxRetries(0))
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func get(c *httpclient.ServiceDiscoveryHTTPClient) (string, error) {
	resp, err := c.DoWith(context.Background(), http.MethodGet, "/", nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return string(b), err
}

func TestHTTPMTLS_DiscoveryIdentityMatches(t *testing.T) {
	ca := mtlstest.NewCA(t)
	info := startMTLSWebServer(t, ca.Source(mtlsUserID))
	if info.Metadata["scheme"] != "https" || info.Metadata[mtls.MetaIdentity] != mtlsUserID {
		t.Fatalf("webserver should advertise https + identity, metadata=%v", info.Metadata)
	}

	c := newMTLSDiscoveryClient(t, &mockDiscovery{services: []discover.ServiceInfo{info}},
		ca.Source(mtlsOrderID), mtls.AuthorizeMemberOf(mtlsTD))
	body, err := get(c)
	if err != nil {
		t.Fatal(err)
	}
	if want := mtlsOrderID + " HTTP/2.0"; body != want {
		t.Fatalf("body = %q, want %q", body, want)
	}
}

func TestHTTPMTLS_TamperedIdentityRejected(t *testing.T) {
	ca := mtlstest.NewCA(t)
	info := startMTLSWebServer(t, ca.Source(mtlsUserID))

	for name, advertised := range map[string]string{
		"other identity": mtlsOrderID,
		"malformed":      "not-a-spiffe-id",
	} {
		t.Run(name, func(t *testing.T) {
			tampered := info
			tampered.Metadata = maps.Clone(info.Metadata)
			tampered.Metadata[mtls.MetaIdentity] = advertised
			c := newMTLSDiscoveryClient(t, &mockDiscovery{services: []discover.ServiceInfo{tampered}},
				ca.Source(mtlsOrderID), mtls.AuthorizeMemberOf(mtlsTD))
			if _, err := get(c); err == nil {
				t.Fatal("request should fail when advertised identity does not match")
			}
		})
	}
}

// 同一地址先按正确身份建立连接,再把声明改掉:后续请求不能复用已按旧身份校验的连接。
func TestHTTPMTLS_PooledConnectionNotReusedAcrossIdentities(t *testing.T) {
	ca := mtlstest.NewCA(t)
	info := startMTLSWebServer(t, ca.Source(mtlsUserID))
	disc := &mockDiscovery{services: []discover.ServiceInfo{info}}
	c := newMTLSDiscoveryClient(t, disc, ca.Source(mtlsOrderID), mtls.AuthorizeMemberOf(mtlsTD))

	if _, err := get(c); err != nil {
		t.Fatalf("first request: %v", err)
	}

	tampered := info
	tampered.Metadata = maps.Clone(info.Metadata)
	tampered.Metadata[mtls.MetaIdentity] = mtlsOrderID
	disc.update([]discover.ServiceInfo{tampered})
	waitForMetadata(t, c, mtlsOrderID)

	if _, err := get(c); err == nil {
		t.Fatal("request must not reuse a connection verified for a different identity")
	}
}

func waitForMetadata(t *testing.T, c *httpclient.ServiceDiscoveryHTTPClient, identity string) {
	t.Helper()
	for range 300 {
		if ss := c.GetServiceInfo(); len(ss) == 1 && ss[0].Metadata[mtls.MetaIdentity] == identity {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timeout waiting for discovery update")
}

func TestHTTPMTLS_UpgradesUndeclaredInstanceToHTTPS(t *testing.T) {
	ca := mtlstest.NewCA(t)
	info := startMTLSWebServer(t, ca.Source(mtlsUserID))
	// 模拟没有任何声明的注册中心(如 k8s 未加注解):客户端仍须走 https,不能退回明文。
	bare := discover.ServiceInfo{ID: info.Addr, Addr: info.Addr, Metadata: map[string]string{}}

	c := newMTLSDiscoveryClient(t, &mockDiscovery{services: []discover.ServiceInfo{bare}},
		ca.Source(mtlsOrderID), mtls.AuthorizeMemberOf(mtlsTD))
	if _, err := get(c); err != nil {
		t.Fatalf("undeclared instance should be reached over https: %v", err)
	}
}

func TestHTTPMTLS_RegistryCannotWidenLocalPolicy(t *testing.T) {
	ca := mtlstest.NewCA(t)
	info := startMTLSWebServer(t, ca.Source(mtlsUserID))

	c := newMTLSDiscoveryClient(t, &mockDiscovery{services: []discover.ServiceInfo{info}},
		ca.Source(mtlsOrderID), mtls.AuthorizeID(mtls.MustParseID(mtlsOrderID)))
	if _, err := get(c); err == nil {
		t.Fatal("local authorizer must still apply")
	}
}

func TestMTLSTransport_Direct(t *testing.T) {
	ca := mtlstest.NewCA(t)
	info := startMTLSWebServer(t, ca.Source(mtlsUserID))
	client := httpclient.NewHTTPClient(httpclient.WithMTLS(ca.Source(mtlsOrderID), mtls.AuthorizeID(mtls.MustParseID(mtlsUserID))))

	resp, err := client.Get("https://" + info.Addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if _, err := client.Get("http://" + info.Addr + "/"); err == nil {
		t.Fatal("mTLS transport must refuse plaintext http")
	}
}
