// Package mtls 提供双向 TLS 的机制:证书来源(Source)、对端身份(SPIFFE ID)与鉴权(Authorizer),
// 以及据此构造的服务端/客户端 tls.Config。只依赖标准库,gRPC/HTTP 等传输层各自包一层即可。
//
// 设计要点:
//   - 证书与信任根每次握手都从 Source 取,FileSource 检测到文件变化会热加载,轮换证书无需重启;
//   - 校验对端时不比对主机名(服务发现给的是 IP,拨号 authority 是服务名,都不适合做证书名),
//     而是"CA 链校验 + Authorizer 判定身份",身份推荐用证书 URI SAN 里的 SPIFFE ID;
//   - 同一个 Source 可同时给服务端和客户端用:一个进程只需配置一次身份;
//   - 服务发现只能传递"期望身份"这类提示(见 MetaIdentity),不能传私钥/信任根,
//     且提示只用于收紧校验,不能放宽本地策略。
//
// 用法:
//
//	src, _ := mtls.NewFileSource("tls.crt", "tls.key", "ca.crt")
//	authz := mtls.AuthorizeMemberOf("prod.example.com")
//	srvCfg := mtls.ServerConfig(src, authz)
//	cliCfg := mtls.ClientConfig(src, authz)
package mtls

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
)

// 服务发现 metadata 约定的 key。只用字母、数字、下划线,兼容 Consul 等对 key 字符集的限制。
const (
	// MetaMode 标记实例的传输安全模式:单向 TLS 为 ModeTLS,双向 TLS 为 ModeMTLS,明文不写。
	MetaMode = "tls_mode"
	// MetaIdentity 是实例证书中的 SPIFFE ID,客户端据此收紧对该实例的身份校验。
	MetaIdentity = "tls_identity"
	// ModeTLS 是 MetaMode 的取值:服务端出示证书,不要求客户端证书。
	ModeTLS = "tls"
	// ModeMTLS 是 MetaMode 的取值:要求双向 TLS。
	ModeMTLS = "mtls"
)

// ErrNoPeerCertificate 表示对端未出示证书。
var ErrNoPeerCertificate = errors.New("mtls: peer presented no certificate")

// Source 提供本端证书与用于校验对端的信任根。实现须并发安全,
// 每次握手都会调用,返回值可随证书轮换而变化。
type Source interface {
	Certificate() (*tls.Certificate, error)
	Roots() (*x509.CertPool, error)
}

// TrustDomainSource 是 Source 的可选扩展,用于 SPIFFE 联邦:按对端 SPIFFE ID 声明的信任域
// 选择信任根,对端证书只用该信任域的 CA 校验。若把多个信任域的 CA 混进同一个池,
// 联邦域的 CA 就能签发冒充本域身份的证书。实现此接口时,对端证书必须携带 SPIFFE ID。
type TrustDomainSource interface {
	Source
	RootsForTrustDomain(trustDomain string) (*x509.CertPool, error)
}

// StaticSource 返回固定证书与信任根的 Source,适合测试或证书由外部管理且不轮换的场景。
func StaticSource(cert tls.Certificate, roots *x509.CertPool) Source {
	return &staticSource{cert: &cert, roots: roots}
}

type staticSource struct {
	cert  *tls.Certificate
	roots *x509.CertPool
}

func (s *staticSource) Certificate() (*tls.Certificate, error) { return s.cert, nil }
func (s *staticSource) Roots() (*x509.CertPool, error)         { return s.roots, nil }

// ServerConfig 返回要求并校验客户端证书的服务端 tls.Config。
// authz 为 nil 时接受任何由信任根签发的证书。
func ServerConfig(src Source, authz Authorizer) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return src.Certificate()
		},
		// 链校验放在 VerifyConnection 里做,以便每次握手取最新的信任根。
		ClientAuth:       tls.RequireAnyClientCert,
		VerifyConnection: verifyPeer(src, authz, x509.ExtKeyUsageClientAuth),
	}
}

// ClientConfig 返回出示本端证书并校验服务端证书的客户端 tls.Config。
// 不校验主机名,对端身份完全由 authz 判定;authz 为 nil 时接受任何由信任根签发的证书。
func ClientConfig(src Source, authz Authorizer) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return src.Certificate()
		},
		// 关闭标准库的"链 + 主机名"校验,改由 VerifyConnection 做"链 + 身份"校验。
		InsecureSkipVerify: true, //nolint:gosec
		VerifyConnection:   verifyPeer(src, authz, x509.ExtKeyUsageServerAuth),
	}
}

func verifyPeer(src Source, authz Authorizer, usage x509.ExtKeyUsage) func(tls.ConnectionState) error {
	return func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return ErrNoPeerCertificate
		}
		leaf := cs.PeerCertificates[0]
		roots, err := peerRoots(src, leaf)
		if err != nil {
			return err
		}
		opts := x509.VerifyOptions{
			Roots:         roots,
			Intermediates: x509.NewCertPool(),
			KeyUsages:     []x509.ExtKeyUsage{usage},
		}
		for _, c := range cs.PeerCertificates[1:] {
			opts.Intermediates.AddCert(c)
		}
		if _, err := leaf.Verify(opts); err != nil {
			return fmt.Errorf("mtls: verify peer certificate: %w", err)
		}
		if authz == nil {
			return nil
		}
		return authz(leaf)
	}
}

func peerRoots(src Source, leaf *x509.Certificate) (*x509.CertPool, error) {
	tds, ok := src.(TrustDomainSource)
	if !ok {
		roots, err := src.Roots()
		if err != nil {
			return nil, fmt.Errorf("mtls: load roots: %w", err)
		}
		return roots, nil
	}
	id, err := IDFromCert(leaf)
	if err != nil {
		return nil, fmt.Errorf("mtls: peer identity: %w", err)
	}
	roots, err := tds.RootsForTrustDomain(id.TrustDomain())
	if err != nil {
		return nil, fmt.Errorf("mtls: load roots for trust domain %q: %w", id.TrustDomain(), err)
	}
	return roots, nil
}

// SourceID 返回 Source 当前证书中的 SPIFFE ID,用于把本端身份写入服务发现 metadata。
func SourceID(src Source) (ID, error) {
	cert, err := src.Certificate()
	if err != nil {
		return ID{}, err
	}
	leaf, err := leafOf(cert)
	if err != nil {
		return ID{}, err
	}
	return IDFromCert(leaf)
}

func leafOf(cert *tls.Certificate) (*x509.Certificate, error) {
	if cert == nil || len(cert.Certificate) == 0 {
		return nil, errors.New("mtls: empty certificate")
	}
	if cert.Leaf != nil {
		return cert.Leaf, nil
	}
	return x509.ParseCertificate(cert.Certificate[0])
}
