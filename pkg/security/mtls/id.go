package mtls

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// ErrNoID 表示证书中没有 SPIFFE ID(spiffe:// 形式的 URI SAN)。
var ErrNoID = errors.New("mtls: certificate has no SPIFFE ID")

// ID 是 SPIFFE ID:spiffe://<trust-domain>/<path>。零值表示无身份。
// 可比较,可直接用 == 判断两个身份是否相同。
type ID struct {
	trustDomain string
	path        string
}

// ParseID 解析 SPIFFE ID。trust domain 统一转小写;不允许端口、userinfo、query、fragment。
func ParseID(s string) (ID, error) {
	u, err := url.Parse(s)
	if err != nil {
		return ID{}, fmt.Errorf("mtls: invalid SPIFFE ID %q: %w", s, err)
	}
	if u.Scheme != "spiffe" {
		return ID{}, fmt.Errorf("mtls: invalid SPIFFE ID %q: scheme must be spiffe", s)
	}
	if u.Host == "" {
		return ID{}, fmt.Errorf("mtls: invalid SPIFFE ID %q: missing trust domain", s)
	}
	if u.User != nil || u.Port() != "" || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return ID{}, fmt.Errorf("mtls: invalid SPIFFE ID %q: must not contain userinfo, port, query or fragment", s)
	}
	if strings.HasSuffix(u.Path, "/") {
		return ID{}, fmt.Errorf("mtls: invalid SPIFFE ID %q: path must not end with /", s)
	}
	return ID{trustDomain: strings.ToLower(u.Host), path: u.Path}, nil
}

// MustParseID 同 ParseID,解析失败时 panic,适合常量式初始化。
func MustParseID(s string) ID {
	id, err := ParseID(s)
	if err != nil {
		panic(err)
	}
	return id
}

// TrustDomain 返回信任域,例如 "prod.example.com"。
func (id ID) TrustDomain() string { return id.trustDomain }

// Path 返回路径部分,例如 "/ns/default/sa/user"。
func (id ID) Path() string { return id.path }

// IsZero 报告是否为零值(无身份)。
func (id ID) IsZero() bool { return id.trustDomain == "" }

// String 返回 spiffe://<trust-domain><path>;零值返回空串。
func (id ID) String() string {
	if id.IsZero() {
		return ""
	}
	return "spiffe://" + id.trustDomain + id.path
}

// IDFromCert 从证书 URI SAN 中取 SPIFFE ID。按 SPIFFE X.509-SVID 规范,
// 证书只能携带一个 SPIFFE ID,出现多个时返回错误。
func IDFromCert(cert *x509.Certificate) (ID, error) {
	var found []*url.URL
	for _, u := range cert.URIs {
		if u.Scheme == "spiffe" {
			found = append(found, u)
		}
	}
	switch len(found) {
	case 0:
		return ID{}, ErrNoID
	case 1:
		return ParseID(found[0].String())
	default:
		return ID{}, fmt.Errorf("mtls: certificate has %d SPIFFE IDs, want exactly one", len(found))
	}
}
