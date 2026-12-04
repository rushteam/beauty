package mtls_test

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rushteam/beauty/pkg/security/mtls"
	"github.com/rushteam/beauty/pkg/security/mtls/mtlstest"
)

const (
	userID  = "spiffe://prod.example.com/svc/user"
	orderID = "spiffe://prod.example.com/svc/order"
)

// handshake 在本地回环 TCP 上完成一次 TLS 握手,返回两端各自的错误。
// 不用 net.Pipe:它无缓冲,对端不读时 alert / close_notify 会一直阻塞。
// TLS 1.3 下客户端可能先于服务端校验客户端证书完成握手,所以服务端错误要单独看。
func handshake(t *testing.T, srvCfg, cliCfg *tls.Config) (srvErr, cliErr error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c2, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c1, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	_ = c1.SetDeadline(deadline)
	_ = c2.SetDeadline(deadline)
	srv, cli := tls.Server(c1, srvCfg), tls.Client(c2, cliCfg)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		srvErr = srv.Handshake()
		_ = srv.Close()
	}()
	go func() {
		defer wg.Done()
		cliErr = cli.Handshake()
		_ = cli.Close()
	}()
	wg.Wait()
	return srvErr, cliErr
}

func TestHandshake_MutualSuccess(t *testing.T) {
	ca := mtlstest.NewCA(t)
	authz := mtls.AuthorizeMemberOf("prod.example.com")
	srvErr, cliErr := handshake(t,
		mtls.ServerConfig(ca.Source(userID), authz),
		mtls.ClientConfig(ca.Source(orderID), authz))
	if srvErr != nil || cliErr != nil {
		t.Fatalf("handshake failed: server=%v client=%v", srvErr, cliErr)
	}
}

func TestHandshake_ClientFromOtherCA(t *testing.T) {
	ca, other := mtlstest.NewCA(t), mtlstest.NewCA(t)
	cliSrc := mtls.StaticSource(other.Issue(orderID), ca.Pool())
	srvErr, _ := handshake(t,
		mtls.ServerConfig(ca.Source(userID), nil),
		mtls.ClientConfig(cliSrc, nil))
	if srvErr == nil {
		t.Fatal("server should reject client certificate signed by an unknown CA")
	}
}

func TestHandshake_ServerFromOtherCA(t *testing.T) {
	ca, other := mtlstest.NewCA(t), mtlstest.NewCA(t)
	srvSrc := mtls.StaticSource(other.Issue(userID), other.Pool())
	_, cliErr := handshake(t,
		mtls.ServerConfig(srvSrc, nil),
		mtls.ClientConfig(ca.Source(orderID), nil))
	if cliErr == nil {
		t.Fatal("client should reject server certificate signed by an unknown CA")
	}
}

func TestHandshake_ClientWithoutCertificate(t *testing.T) {
	ca := mtlstest.NewCA(t)
	srvErr, _ := handshake(t,
		mtls.ServerConfig(ca.Source(userID), nil),
		&tls.Config{RootCAs: ca.Pool(), InsecureSkipVerify: true}) //nolint:gosec
	if srvErr == nil {
		t.Fatal("server should require a client certificate")
	}
}

func TestHandshake_AuthorizerRejects(t *testing.T) {
	ca := mtlstest.NewCA(t)
	_, cliErr := handshake(t,
		mtls.ServerConfig(ca.Source(userID), nil),
		mtls.ClientConfig(ca.Source(orderID), mtls.AuthorizeID(mtls.MustParseID(orderID))))
	if !errors.Is(cliErr, mtls.ErrUnauthorized) {
		t.Fatalf("client should reject unexpected server ID, got %v", cliErr)
	}
}

type federatedSource struct {
	mtls.Source
	byTD map[string]*x509.CertPool
}

func (f federatedSource) RootsForTrustDomain(td string) (*x509.CertPool, error) {
	if p, ok := f.byTD[td]; ok {
		return p, nil
	}
	return nil, errors.New("unknown trust domain")
}

func TestHandshake_TrustDomainSource(t *testing.T) {
	caA, caB := mtlstest.NewCA(t), mtlstest.NewCA(t)
	srv := federatedSource{
		Source: caA.Source("spiffe://a.example/svc/server"),
		byTD:   map[string]*x509.CertPool{"a.example": caA.Pool(), "b.example": caB.Pool()},
	}
	cases := []struct {
		name   string
		client mtls.Source
		ok     bool
	}{
		{"own domain", caA.Source("spiffe://a.example/svc/client"), true},
		{"federated domain", caB.Source("spiffe://b.example/svc/client"), true},
		// 联邦域的 CA 不能为本域身份背书。
		{"federated CA impersonates own domain", caB.Source("spiffe://a.example/svc/client"), false},
		{"unknown domain", caB.Source("spiffe://c.example/svc/client"), false},
		{"no SPIFFE ID", caA.Source("", "client.internal"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srvErr, _ := handshake(t,
				mtls.ServerConfig(srv, nil),
				mtls.ClientConfig(mtls.StaticSource(mustCert(t, c.client), caA.Pool()), nil))
			if (srvErr == nil) != c.ok {
				t.Fatalf("server err=%v, want ok=%v", srvErr, c.ok)
			}
		})
	}
}

func mustCert(t *testing.T, src mtls.Source) tls.Certificate {
	t.Helper()
	c, err := src.Certificate()
	if err != nil {
		t.Fatal(err)
	}
	return *c
}

func TestParseID(t *testing.T) {
	id, err := mtls.ParseID("spiffe://Prod.Example.com/ns/default/sa/user")
	if err != nil {
		t.Fatal(err)
	}
	if id.TrustDomain() != "prod.example.com" || id.Path() != "/ns/default/sa/user" {
		t.Fatalf("unexpected parse result: %q %q", id.TrustDomain(), id.Path())
	}
	if id.String() != "spiffe://prod.example.com/ns/default/sa/user" {
		t.Fatalf("unexpected String(): %s", id)
	}
	if id != mtls.MustParseID("spiffe://prod.example.com/ns/default/sa/user") {
		t.Fatal("equal IDs should compare equal")
	}

	for _, bad := range []string{
		"",
		"https://prod.example.com/svc",
		"spiffe:///svc",
		"spiffe://prod.example.com:8443/svc",
		"spiffe://user@prod.example.com/svc",
		"spiffe://prod.example.com/svc?x=1",
		"spiffe://prod.example.com/svc#frag",
		"spiffe://prod.example.com/svc/",
	} {
		if _, err := mtls.ParseID(bad); err == nil {
			t.Errorf("ParseID(%q) should fail", bad)
		}
	}
}

func TestIDFromCert(t *testing.T) {
	ca := mtlstest.NewCA(t)
	leaf := ca.Issue(userID).Leaf
	id, err := mtls.IDFromCert(leaf)
	if err != nil || id.String() != userID {
		t.Fatalf("IDFromCert = %v, %v", id, err)
	}

	noID := ca.Issue("", "user.internal").Leaf
	if _, err := mtls.IDFromCert(noID); !errors.Is(err, mtls.ErrNoID) {
		t.Fatalf("want ErrNoID, got %v", err)
	}
}

func TestAuthorizers(t *testing.T) {
	ca := mtlstest.NewCA(t)
	user := ca.Issue(userID, "user.internal").Leaf
	plain := ca.Issue("", "user.internal").Leaf

	cases := []struct {
		name  string
		authz mtls.Authorizer
		leaf  bool // true 用 user,false 用 plain
		ok    bool
	}{
		{"any", mtls.AuthorizeAny(), false, true},
		{"id match", mtls.AuthorizeID(mtls.MustParseID(userID)), true, true},
		{"id mismatch", mtls.AuthorizeID(mtls.MustParseID(orderID)), true, false},
		{"id without spiffe", mtls.AuthorizeID(mtls.MustParseID(userID)), false, false},
		{"member", mtls.AuthorizeMemberOf("PROD.example.com"), true, true},
		{"not member", mtls.AuthorizeMemberOf("staging.example.com"), true, false},
		{"dns match", mtls.AuthorizeDNS("other.internal", "user.internal"), false, true},
		{"dns mismatch", mtls.AuthorizeDNS("order.internal"), false, false},
		{"all ok", mtls.AuthorizeAll(nil, mtls.AuthorizeMemberOf("prod.example.com"), mtls.AuthorizeDNS("user.internal")), true, true},
		{"all one fails", mtls.AuthorizeAll(mtls.AuthorizeMemberOf("prod.example.com"), mtls.AuthorizeDNS("x.internal")), true, false},
	}
	for _, c := range cases {
		leaf := plain
		if c.leaf {
			leaf = user
		}
		err := c.authz(leaf)
		if (err == nil) != c.ok {
			t.Errorf("%s: err=%v, want ok=%v", c.name, err, c.ok)
		}
		if err != nil && !errors.Is(err, mtls.ErrUnauthorized) {
			t.Errorf("%s: error should wrap ErrUnauthorized: %v", c.name, err)
		}
	}
}

func writeFiles(t *testing.T, dir string, certPEM, keyPEM, caPEM []byte, mtime time.Time) (certFile, keyFile, caFile string) {
	t.Helper()
	certFile = filepath.Join(dir, "tls.crt")
	keyFile = filepath.Join(dir, "tls.key")
	caFile = filepath.Join(dir, "ca.crt")
	for f, b := range map[string][]byte{certFile: certPEM, keyFile: keyPEM, caFile: caPEM} {
		if b == nil {
			continue
		}
		if err := os.WriteFile(f, b, 0o600); err != nil {
			t.Fatal(err)
		}
		// 显式设置 mtime,避免文件系统时间精度导致"内容变了但 stamp 没变"。
		if err := os.Chtimes(f, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	return certFile, keyFile, caFile
}

func TestFileSource_Reload(t *testing.T) {
	ca := mtlstest.NewCA(t)
	dir := t.TempDir()
	base := time.Now().Add(-time.Hour)

	certPEM, keyPEM := ca.IssuePEM(userID)
	certFile, keyFile, caFile := writeFiles(t, dir, certPEM, keyPEM, ca.PEM(), base)

	var reloadErrs []error
	var mu sync.Mutex
	src, err := mtls.NewFileSource(certFile, keyFile, caFile,
		mtls.WithReloadInterval(0),
		mtls.WithReloadErrorHandler(func(err error) {
			mu.Lock()
			reloadErrs = append(reloadErrs, err)
			mu.Unlock()
		}))
	if err != nil {
		t.Fatal(err)
	}
	if id, _ := mtls.SourceID(src); id.String() != userID {
		t.Fatalf("initial ID = %s", id)
	}

	// 证书轮换:新证书生效。
	certPEM, keyPEM = ca.IssuePEM(orderID)
	writeFiles(t, dir, certPEM, keyPEM, nil, base.Add(time.Minute))
	if id, _ := mtls.SourceID(src); id.String() != orderID {
		t.Fatalf("after rotation ID = %s, want %s", id, orderID)
	}

	// 写坏私钥:保留旧证书并回调错误。
	writeFiles(t, dir, nil, []byte("garbage"), nil, base.Add(2*time.Minute))
	if id, _ := mtls.SourceID(src); id.String() != orderID {
		t.Fatalf("broken reload should keep old certificate, got %s", id)
	}
	mu.Lock()
	n := len(reloadErrs)
	mu.Unlock()
	if n == 0 {
		t.Fatal("reload error handler should be called")
	}
	if err := src.Reload(); err == nil {
		t.Fatal("explicit Reload should report the error")
	}
}

func TestFileSource_Interval(t *testing.T) {
	ca := mtlstest.NewCA(t)
	dir := t.TempDir()
	base := time.Now().Add(-time.Hour)
	certPEM, keyPEM := ca.IssuePEM(userID)
	certFile, keyFile, caFile := writeFiles(t, dir, certPEM, keyPEM, ca.PEM(), base)

	src, err := mtls.NewFileSource(certFile, keyFile, caFile, mtls.WithReloadInterval(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	// 首次检查发生在 NewFileSource 之后的第一次调用;之后一小时内不再 stat。
	_, _ = src.Certificate()
	certPEM, keyPEM = ca.IssuePEM(orderID)
	writeFiles(t, dir, certPEM, keyPEM, nil, base.Add(time.Minute))
	if id, _ := mtls.SourceID(src); id.String() != userID {
		t.Fatalf("within interval ID should stay %s, got %s", userID, id)
	}
	if err := src.Reload(); err != nil {
		t.Fatal(err)
	}
	if id, _ := mtls.SourceID(src); id.String() != orderID {
		t.Fatalf("after Reload ID = %s, want %s", id, orderID)
	}
}

func TestNewFileSource_Errors(t *testing.T) {
	ca := mtlstest.NewCA(t)
	dir := t.TempDir()
	certPEM, keyPEM := ca.IssuePEM(userID)
	certFile, keyFile, _ := writeFiles(t, dir, certPEM, keyPEM, nil, time.Now())

	if _, err := mtls.NewFileSource(certFile, keyFile, filepath.Join(dir, "missing.crt")); err == nil {
		t.Fatal("missing CA file should fail")
	}
	badCA := filepath.Join(dir, "bad-ca.crt")
	if err := os.WriteFile(badCA, []byte("not a pem"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := mtls.NewFileSource(certFile, keyFile, badCA); err == nil {
		t.Fatal("CA file without certificates should fail")
	}
}
