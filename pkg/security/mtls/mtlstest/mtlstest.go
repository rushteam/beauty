// Package mtlstest 提供测试用的内存 CA:一行生成根证书,按 SPIFFE ID / DNS 名签发叶子证书。
// 仅用于测试,证书与私钥不落盘、不做任何保护。
package mtlstest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/url"
	"testing"
	"time"

	"github.com/rushteam/beauty/pkg/security/mtls"
)

// CA 是测试用的自签根 CA。
type CA struct {
	t    testing.TB
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

// NewCA 生成一个新的自签根 CA,出错时 t.Fatal。
func NewCA(t testing.TB) *CA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("mtlstest: generate CA key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial(t),
		Subject:               pkix.Name{CommonName: "mtlstest CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("mtlstest: create CA certificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("mtlstest: parse CA certificate: %v", err)
	}
	return &CA{
		t:    t,
		cert: cert,
		key:  key,
		pem:  pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
	}
}

// Pool 返回只含该 CA 的信任根。
func (ca *CA) Pool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(ca.cert)
	return p
}

// PEM 返回 CA 证书的 PEM 编码。
func (ca *CA) PEM() []byte { return ca.pem }

// IssuePEM 签发同时可用于服务端与客户端认证的叶子证书,返回 PEM 编码的证书与私钥。
// spiffeID 非空时写入 URI SAN;dnsNames 写入 DNS SAN。
func (ca *CA) IssuePEM(spiffeID string, dnsNames ...string) (certPEM, keyPEM []byte) {
	ca.t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		ca.t.Fatalf("mtlstest: generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(ca.t),
		Subject:      pkix.Name{CommonName: "mtlstest leaf"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:     dnsNames,
	}
	if spiffeID != "" {
		u, err := url.Parse(spiffeID)
		if err != nil {
			ca.t.Fatalf("mtlstest: parse SPIFFE ID: %v", err)
		}
		tmpl.URIs = []*url.URL{u}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		ca.t.Fatalf("mtlstest: create certificate: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		ca.t.Fatalf("mtlstest: marshal key: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

// Issue 同 IssuePEM,返回 tls.Certificate。
func (ca *CA) Issue(spiffeID string, dnsNames ...string) tls.Certificate {
	ca.t.Helper()
	certPEM, keyPEM := ca.IssuePEM(spiffeID, dnsNames...)
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		ca.t.Fatalf("mtlstest: load key pair: %v", err)
	}
	return cert
}

// Source 签发叶子证书并返回以该 CA 为信任根的 mtls.Source。
func (ca *CA) Source(spiffeID string, dnsNames ...string) mtls.Source {
	ca.t.Helper()
	return mtls.StaticSource(ca.Issue(spiffeID, dnsNames...), ca.Pool())
}

func serial(t testing.TB) *big.Int {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		t.Fatalf("mtlstest: serial: %v", err)
	}
	return n
}
