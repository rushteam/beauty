package spire

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"

	"github.com/rushteam/beauty/pkg/security/mtls"
	"github.com/spiffe/go-spiffe/v2/bundle/x509bundle"
	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/spiffe/go-spiffe/v2/svid/x509svid"
)

// MTLSSource 把 Workload API 下发的 X509-SVID 与 trust bundle 适配为核心 mtls.Source,
// 可直接用于 grpcserver.WithMTLS / grpcclient.WithMTLS / webserver.WithMTLS / resty.WithHTTPMTLS。
// 走这条路时,服务端会把自己的 SPIFFE ID 写入注册 metadata,客户端据此校验实例身份。
//
// 返回值实现 mtls.TrustDomainSource:对端证书只用其 SPIFFE ID 所属信任域的 bundle 校验,
// 联邦信任域(SPIRE 自动下发)开箱可用,且联邦域 CA 无法冒充本域身份。
//
//	src := source.MTLSSource()
//	authz := mtls.AuthorizeMemberOf("example.org")
//	grpcserver.New(":9090", register, grpcserver.WithMTLS(src, authz))
func (s *Source) MTLSSource() mtls.Source {
	return NewMTLSSource(s.x509, s.x509)
}

// NewMTLSSource 用任意 SVID 来源与 bundle 来源构造 mtls.Source,便于测试或接入非 Workload API 的实现。
func NewMTLSSource(svids x509svid.Source, bundles x509bundle.Source) mtls.Source {
	return &mtlsSource{svids: svids, bundles: bundles}
}

type mtlsSource struct {
	svids   x509svid.Source
	bundles x509bundle.Source
}

var _ mtls.TrustDomainSource = (*mtlsSource)(nil)

func (m *mtlsSource) Certificate() (*tls.Certificate, error) {
	svid, err := m.svids.GetX509SVID()
	if err != nil {
		return nil, fmt.Errorf("spire: get X509-SVID: %w", err)
	}
	if len(svid.Certificates) == 0 {
		return nil, errors.New("spire: X509-SVID has no certificate")
	}
	cert := &tls.Certificate{
		Certificate: make([][]byte, 0, len(svid.Certificates)),
		PrivateKey:  svid.PrivateKey,
		Leaf:        svid.Certificates[0],
	}
	for _, c := range svid.Certificates {
		cert.Certificate = append(cert.Certificate, c.Raw)
	}
	return cert, nil
}

// Roots 返回本端 SVID 所在信任域的 bundle。
func (m *mtlsSource) Roots() (*x509.CertPool, error) {
	svid, err := m.svids.GetX509SVID()
	if err != nil {
		return nil, fmt.Errorf("spire: get X509-SVID: %w", err)
	}
	return m.roots(svid.ID.TrustDomain())
}

func (m *mtlsSource) RootsForTrustDomain(trustDomain string) (*x509.CertPool, error) {
	td, err := parseTrustDomain(trustDomain)
	if err != nil {
		return nil, err
	}
	return m.roots(td)
}

func (m *mtlsSource) roots(td spiffeid.TrustDomain) (*x509.CertPool, error) {
	b, err := m.bundles.GetX509BundleForTrustDomain(td)
	if err != nil {
		return nil, fmt.Errorf("spire: get bundle for %q: %w", td, err)
	}
	pool := x509.NewCertPool()
	for _, a := range b.X509Authorities() {
		pool.AddCert(a)
	}
	return pool, nil
}
