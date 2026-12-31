package webserver

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"time"

	"github.com/rushteam/beauty/pkg/service/discover"
	"github.com/rushteam/beauty/pkg/service/logger"
	"github.com/rushteam/beauty/pkg/utils/addr"
	"github.com/rushteam/beauty/pkg/utils/uuid"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

var _ discover.Service = (*Server)(nil)

type Option func(*Server)

func WithServiceName(name string) Option {
	return func(s *Server) {
		s.name = name
	}
}

// WithShutdownTimeout 设置 HTTP 服务优雅关闭的最长等待时间，默认 30s。
func WithShutdownTimeout(d time.Duration) Option {
	return func(s *Server) {
		s.shutdownTimeout = d
	}
}

func WithReadTimeout(d time.Duration) Option {
	return func(s *Server) {
		s.readTimeout = d
	}
}

func WithWriteTimeout(d time.Duration) Option {
	return func(s *Server) {
		s.writeTimeout = d
	}
}

func WithIdleTimeout(d time.Duration) Option {
	return func(s *Server) {
		s.idleTimeout = d
	}
}

// WithReadHeaderTimeout 限制读取请求头的时间,防范 slow-loris;不影响请求体和长连接/SSE 响应。
func WithReadHeaderTimeout(d time.Duration) Option {
	return func(s *Server) {
		s.readHeaderTimeout = d
	}
}

// WithVersion 将服务版本写入 metadata，注册到注册中心后可见，灰度发布时可用于流量路由。
func WithVersion(version string) Option {
	return func(s *Server) {
		s.metadata["version"] = version
	}
}

// WithTLS 通过证书文件启用 HTTPS。certFile 和 keyFile 为 PEM 格式文件路径。
func WithTLS(certFile, keyFile string) Option {
	return func(s *Server) {
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			panic(fmt.Sprintf("webserver: failed to load TLS key pair: %v", err))
		}
		if s.Server.TLSConfig == nil {
			s.Server.TLSConfig = &tls.Config{}
		}
		s.Server.TLSConfig.Certificates = append(s.Server.TLSConfig.Certificates, cert)
		s.markTLS()
	}
}

// WithTLSConfig 通过自定义 tls.Config 启用 HTTPS，适合自定义 CA 等场景；mTLS 优先用 WithMTLS。
func WithTLSConfig(cfg *tls.Config) Option {
	return func(s *Server) {
		s.Server.TLSConfig = cfg
		if cfg != nil {
			s.markTLS()
		}
	}
}

func WithMetadata(md map[string]string) Option {
	return func(s *Server) {
		maps.Copy(s.metadata, md)
	}
}

// WithRegionInfo 设置地域信息（region/zone/campus），与 grpcserver.WithRegionInfo 对齐。
// 用于 LocalityRouter 地域亲和路由和 LabelFilter 标签过滤。
func WithRegionInfo(region, zone, campus string) Option {
	return func(s *Server) {
		s.metadata["region"] = region
		s.metadata["zone"] = zone
		s.metadata["campus"] = campus
	}
}

// WithMiddleware 添加 HTTP 中间件
func WithMiddleware(middlewares ...func(http.Handler) http.Handler) Option {
	return func(s *Server) {
		if s.middlewares == nil {
			s.middlewares = make([]func(http.Handler) http.Handler, 0)
		}
		s.middlewares = append(s.middlewares, middlewares...)
	}
}

func New(addr string, mux http.Handler, opts ...Option) *Server {
	s := &Server{
		id:              uuid.New(),
		name:            "http-server",
		metadata:        map[string]string{"kind": "http"},
		middlewares:     make([]func(http.Handler) http.Handler, 0),
		ready:           make(chan struct{}),
		shutdownTimeout: 30 * time.Second,
		// Read/Write/Idle 默认不设超时（0 = 不限）：长连接/SSE/流式响应开箱可用，
		// 生产环境按需用 WithReadTimeout / WithWriteTimeout / WithIdleTimeout 设置。
		// 注意：未设读超时时建议自行防范 slow-loris（如在反代层限制）。
		readTimeout:  0,
		writeTimeout: 0,
		idleTimeout:  0,
		Server:       &http.Server{},
	}

	// 应用选项
	for _, o := range opts {
		o(s)
	}

	// 应用中间件（从外到内的顺序）
	handler := mux
	for i := len(s.middlewares) - 1; i >= 0; i-- {
		handler = s.middlewares[i](handler)
	}
	// 最外层包裹 OTel HTTP 追踪
	s.Server.Addr = addr
	s.Server.Handler = otelhttp.NewHandler(handler, s.name)
	s.Server.ReadTimeout = s.readTimeout
	s.Server.ReadHeaderTimeout = s.readHeaderTimeout
	s.Server.WriteTimeout = s.writeTimeout
	s.Server.IdleTimeout = s.idleTimeout

	return s
}

type Server struct {
	id                string
	name              string
	metadata          map[string]string
	middlewares       []func(http.Handler) http.Handler
	ready             chan struct{}
	shutdownTimeout   time.Duration
	readTimeout       time.Duration
	readHeaderTimeout time.Duration
	writeTimeout      time.Duration
	idleTimeout       time.Duration

	*http.Server
}

func (s *Server) Start(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.Server.Addr)
	if err != nil {
		return err
	}
	s.Server.Addr = ln.Addr().String()
	return s.serve(ctx, ln)
}

func (s *Server) serve(ctx context.Context, ln net.Listener) error {
	close(s.ready)
	serveDone := make(chan struct{})
	var serveErr error
	go func() {
		defer close(serveDone)
		logger.Info("web server serve", slog.String("addr", s.Server.Addr))
		if s.Server.TLSConfig != nil {
			serveErr = s.Serve(tls.NewListener(ln, s.Server.TLSConfig))
		} else {
			serveErr = s.Serve(ln)
		}
		if serveErr == http.ErrServerClosed {
			serveErr = nil
		}
	}()
	select {
	case <-serveDone:
	case <-ctx.Done():
	}
	logger.Info("web server stopping...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), s.shutdownTimeout)
	defer cancel()
	err := s.Shutdown(shutdownCtx)
	if err != nil {
		// Shutdown 超时后仍保留活跃连接，显式关闭以解除阻塞并取消请求上下文。
		_ = s.Close()
	}
	<-serveDone
	if serveErr != nil {
		return serveErr
	}
	if err != nil {
		logger.Error("web server shutdown error", "error", err)
		return err
	}
	logger.Info("web server stopped")
	return nil
}

func (s *Server) Ready() <-chan struct{} {
	return s.ready
}

func (s *Server) String() string {
	return addr.ParseHostPort(s.Server.Addr)
}

func (s *Server) ID() string {
	return s.id
}
func (s *Server) Name() string {
	return s.name
}

func (s *Server) Kind() string {
	return "http"
}

func (s *Server) Addr() string {
	return addr.ParseHostPort(s.Server.Addr)
}

func (s *Server) Metadata() map[string]string {
	return s.metadata
}
