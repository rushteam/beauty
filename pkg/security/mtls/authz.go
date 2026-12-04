package mtls

import (
	"crypto/x509"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// ErrUnauthorized 表示对端证书已通过链校验,但身份不被允许。Authorizer 返回的错误都包装它。
var ErrUnauthorized = errors.New("mtls: peer not authorized")

// Authorizer 在证书链校验通过后判定对端身份,返回非 nil 即拒绝握手。
// leaf 是对端叶子证书。
type Authorizer func(leaf *x509.Certificate) error

// AuthorizeAny 接受任何由信任根签发的证书。
func AuthorizeAny() Authorizer {
	return func(*x509.Certificate) error { return nil }
}

// AuthorizeID 只接受 SPIFFE ID 在给定集合中的对端。
func AuthorizeID(ids ...ID) Authorizer {
	return func(leaf *x509.Certificate) error {
		got, err := IDFromCert(leaf)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrUnauthorized, err)
		}
		if !slices.Contains(ids, got) {
			return fmt.Errorf("%w: unexpected ID %q", ErrUnauthorized, got)
		}
		return nil
	}
}

// AuthorizeMemberOf 只接受 SPIFFE ID 属于给定信任域的对端。
func AuthorizeMemberOf(trustDomains ...string) Authorizer {
	allowed := make([]string, len(trustDomains))
	for i, td := range trustDomains {
		allowed[i] = strings.ToLower(td)
	}
	return func(leaf *x509.Certificate) error {
		got, err := IDFromCert(leaf)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrUnauthorized, err)
		}
		if !slices.Contains(allowed, got.TrustDomain()) {
			return fmt.Errorf("%w: trust domain %q not allowed", ErrUnauthorized, got.TrustDomain())
		}
		return nil
	}
}

// AuthorizeDNS 只接受证书 DNS SAN 匹配任一给定名字的对端,适合不带 SPIFFE ID 的传统证书。
func AuthorizeDNS(names ...string) Authorizer {
	return func(leaf *x509.Certificate) error {
		for _, n := range names {
			if leaf.VerifyHostname(n) == nil {
				return nil
			}
		}
		return fmt.Errorf("%w: certificate DNS names %v match none of %v", ErrUnauthorized, leaf.DNSNames, names)
	}
}

// AuthorizeAll 组合多个 Authorizer,全部通过才放行;nil 项被忽略。
func AuthorizeAll(authzs ...Authorizer) Authorizer {
	return func(leaf *x509.Certificate) error {
		for _, a := range authzs {
			if a == nil {
				continue
			}
			if err := a(leaf); err != nil {
				return err
			}
		}
		return nil
	}
}
