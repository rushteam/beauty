package webserver

import (
	"crypto/x509"
	"net/http"

	"github.com/rushteam/beauty/pkg/security/mtls"
	"github.com/rushteam/beauty/pkg/service/logger"
)

// WithMTLS 启用 HTTPS 双向 TLS：要求客户端出示由 src 信任根签发的证书，并交给 authz 判定身份
// （nil 表示接受任何受信证书）。证书每次握手从 src 取，配合 mtls.FileSource 可热轮换。
//
// 同时在注册 metadata 中写入 scheme=https、mtls.MetaMode，以及证书中的 SPIFFE ID（mtls.MetaIdentity），
// 服务发现 HTTP 客户端（resty.WithHTTPMTLS）据此选择 https 并校验实例身份。
//
// 注意：不出示证书的调用方（如 Kubernetes HTTP 探针）会在握手阶段被拒绝，探针请改用 TCP 或独立端口。
func WithMTLS(src mtls.Source, authz mtls.Authorizer) Option {
	return func(s *Server) {
		cfg := mtls.ServerConfig(src, authz)
		cfg.NextProtos = []string{"h2", "http/1.1"}
		s.Server.TLSConfig = cfg
		s.metadata["scheme"] = "https"
		s.metadata[mtls.MetaMode] = mtls.ModeMTLS
		id, err := mtls.SourceID(src)
		if err != nil {
			logger.Warn("webserver: mTLS certificate has no usable SPIFFE ID, identity not advertised", "error", err)
			return
		}
		s.metadata[mtls.MetaIdentity] = id.String()
	}
}

// markTLS 在注册 metadata 中声明 scheme=https 与单向 TLS，服务发现 HTTP 客户端据此改用 https，
// 注册中心据此向网关登记 HTTPS；不降级 WithMTLS 已写入的 mtls。
func (s *Server) markTLS() {
	s.metadata["scheme"] = "https"
	if s.metadata[mtls.MetaMode] != mtls.ModeMTLS {
		s.metadata[mtls.MetaMode] = mtls.ModeTLS
	}
}

// PeerCertificate 返回请求对端（客户端）的叶子证书；非 TLS 请求或对端未出示证书时返回 false。
func PeerCertificate(r *http.Request) (*x509.Certificate, bool) {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return nil, false
	}
	return r.TLS.PeerCertificates[0], true
}

// PeerID 返回请求对端证书中的 SPIFFE ID。
func PeerID(r *http.Request) (mtls.ID, bool) {
	cert, ok := PeerCertificate(r)
	if !ok {
		return mtls.ID{}, false
	}
	id, err := mtls.IDFromCert(cert)
	if err != nil {
		return mtls.ID{}, false
	}
	return id, true
}
