package resty

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"sync"

	"github.com/rushteam/beauty/pkg/security/mtls"
)

// advertisedIdentityKey 是请求 context 中存放"选中实例在注册中心声明的身份"的 key,
// 由 discoveryTransport 写入、mtlsTransport 读取。
type advertisedIdentityKey struct{}

// NewMTLSTransport 返回双向 TLS 的 RoundTripper:出示 src 的证书,按 src 的信任根校验服务端证书链,
// 再交给 authz 判定服务端身份(nil 表示接受任何受信证书)。不校验主机名,拒绝非 https 请求。
//
// 配合服务发现(WithHTTPMTLS)时,若选中实例声明了 mtls.MetaIdentity,还要求服务端证书身份与之一致。
// 不同期望身份使用各自独立的连接池:http.Transport 只按地址复用连接,共用连接池时,
// 按身份 A 校验过的连接可能被期望身份 B 的请求复用。
func NewMTLSTransport(src mtls.Source, authz mtls.Authorizer) http.RoundTripper {
	return &mtlsTransport{
		src:   src,
		authz: authz,
		def:   newTLSTransport(mtls.ClientConfig(src, authz)),
		byID:  make(map[mtls.ID]*http.Transport),
	}
}

// WithMTLS 让 NewHTTPClient 使用 NewMTLSTransport 作为最内层传输。
func WithMTLS(src mtls.Source, authz mtls.Authorizer) ClientOption {
	return WithBaseTransport(NewMTLSTransport(src, authz))
}

// WithHTTPMTLS 让服务发现客户端以双向 TLS 访问实例:强制 https(不会因实例未声明 scheme 而走明文),
// 并校验实例在注册中心声明的身份。声明只用于收紧校验,authz 始终生效。
func WithHTTPMTLS(src mtls.Source, authz mtls.Authorizer) HTTPDiscoveryOption {
	return func(c *discoveryConfig) {
		c.base = NewMTLSTransport(src, authz)
		c.requireTLS = true
	}
}

type mtlsTransport struct {
	src   mtls.Source
	authz mtls.Authorizer
	def   *http.Transport

	mu   sync.Mutex
	byID map[mtls.ID]*http.Transport
}

func (t *mtlsTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" {
		closeRequestBody(req)
		return nil, fmt.Errorf("resty: mTLS transport refuses %s request to %s", req.URL.Scheme, req.URL.Host)
	}
	advertised, _ := req.Context().Value(advertisedIdentityKey{}).(string)
	if advertised == "" {
		return t.def.RoundTrip(req)
	}
	id, err := mtls.ParseID(advertised)
	if err != nil {
		closeRequestBody(req)
		return nil, fmt.Errorf("resty: invalid advertised identity for %s: %w", req.URL.Host, err)
	}
	return t.transportFor(id).RoundTrip(req)
}

func (t *mtlsTransport) transportFor(id mtls.ID) *http.Transport {
	t.mu.Lock()
	defer t.mu.Unlock()
	if tr, ok := t.byID[id]; ok {
		return tr
	}
	authz := mtls.AuthorizeAll(t.authz, mtls.AuthorizeID(id))
	tr := newTLSTransport(mtls.ClientConfig(t.src, authz))
	t.byID[id] = tr
	return tr
}

// CloseIdleConnections 供 http.Client.CloseIdleConnections 转调。
func (t *mtlsTransport) CloseIdleConnections() {
	t.def.CloseIdleConnections()
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, tr := range t.byID {
		tr.CloseIdleConnections()
	}
}

func newTLSTransport(cfg *tls.Config) *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = cfg
	return tr
}

func closeRequestBody(req *http.Request) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
}

func withAdvertisedIdentity(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, advertisedIdentityKey{}, id)
}
