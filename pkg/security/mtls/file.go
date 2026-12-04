package mtls

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// FileSource 从 PEM 文件加载证书、私钥与 CA,并在文件变化时热加载。
//
// 检查是惰性的:取证书时若距上次检查超过 reloadInterval,就 stat 一次文件(mtime+size),
// 有变化才重新解析;不起后台 goroutine,无需 Close。重新加载失败时保留旧证书并回调 onError,
// 这样写文件过程中的半成品不会打断服务。stat 跟随符号链接,兼容 Kubernetes Secret 挂载的原子切换。
type FileSource struct {
	certFile, keyFile, caFile string
	interval                  time.Duration
	onError                   func(error)

	mu        sync.Mutex // 串行化重新加载
	snap      atomic.Pointer[fileSnapshot]
	nextCheck atomic.Int64 // unix nano
}

type fileSnapshot struct {
	cert   *tls.Certificate
	roots  *x509.CertPool
	stamps [3]fileStamp
}

type fileStamp struct {
	modTime int64 // unix nano
	size    int64
}

// FileOption 配置 FileSource。
type FileOption func(*FileSource)

// WithReloadInterval 设置检查文件变化的最小间隔,默认 1 分钟;<=0 表示每次取证书都检查。
func WithReloadInterval(d time.Duration) FileOption {
	return func(s *FileSource) { s.interval = d }
}

// WithReloadErrorHandler 设置热加载失败时的回调(此时继续使用旧证书)。
func WithReloadErrorHandler(fn func(error)) FileOption {
	return func(s *FileSource) { s.onError = fn }
}

// NewFileSource 加载 certFile/keyFile(本端证书链与私钥)和 caFile(信任根,可含多张证书)。
// 首次加载失败直接返回错误。
func NewFileSource(certFile, keyFile, caFile string, opts ...FileOption) (*FileSource, error) {
	s := &FileSource{
		certFile: certFile,
		keyFile:  keyFile,
		caFile:   caFile,
		interval: time.Minute,
	}
	for _, o := range opts {
		o(s)
	}
	if err := s.Reload(); err != nil {
		return nil, err
	}
	return s, nil
}

// Certificate 实现 Source。
func (s *FileSource) Certificate() (*tls.Certificate, error) {
	s.maybeReload()
	return s.snap.Load().cert, nil
}

// Roots 实现 Source。
func (s *FileSource) Roots() (*x509.CertPool, error) {
	s.maybeReload()
	return s.snap.Load().roots, nil
}

// Reload 立即重新加载文件(不论是否变化),可用于 SIGHUP 等外部触发。
// 失败时保留旧证书并返回错误。
func (s *FileSource) Reload() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	stamps, err := s.stat()
	if err != nil {
		return err
	}
	return s.load(stamps)
}

func (s *FileSource) maybeReload() {
	now := time.Now().UnixNano()
	if now < s.nextCheck.Load() {
		return
	}
	// 已有其他握手在检查时直接用当前证书,不阻塞。
	if !s.mu.TryLock() {
		return
	}
	defer s.mu.Unlock()
	s.nextCheck.Store(now + int64(s.interval))

	stamps, err := s.stat()
	if err == nil {
		if stamps == s.snap.Load().stamps {
			return
		}
		err = s.load(stamps)
	}
	if err != nil && s.onError != nil {
		s.onError(err)
	}
}

func (s *FileSource) stat() ([3]fileStamp, error) {
	var stamps [3]fileStamp
	for i, f := range [3]string{s.certFile, s.keyFile, s.caFile} {
		fi, err := os.Stat(f)
		if err != nil {
			return stamps, fmt.Errorf("mtls: stat %s: %w", f, err)
		}
		stamps[i] = fileStamp{modTime: fi.ModTime().UnixNano(), size: fi.Size()}
	}
	return stamps, nil
}

// load 须持有 s.mu。
func (s *FileSource) load(stamps [3]fileStamp) error {
	cert, err := tls.LoadX509KeyPair(s.certFile, s.keyFile)
	if err != nil {
		return fmt.Errorf("mtls: load key pair: %w", err)
	}
	caPEM, err := os.ReadFile(s.caFile)
	if err != nil {
		return fmt.Errorf("mtls: read CA file: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return errors.New("mtls: no valid certificate in CA file " + s.caFile)
	}
	s.snap.Store(&fileSnapshot{cert: &cert, roots: roots, stamps: stamps})
	return nil
}
