package grpcserver

import (
	"context"
	"crypto/tls"
	"fmt"
	"maps"
	"net"
	"time"

	"github.com/rushteam/beauty/pkg/middleware/recovery"
	"github.com/rushteam/beauty/pkg/service/discover"
	"github.com/rushteam/beauty/pkg/service/logger"
	"github.com/rushteam/beauty/pkg/utils/addr"
	"github.com/rushteam/beauty/pkg/utils/uuid"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"
)

var _ discover.Service = (*Server)(nil)

type Option func(*Server)

func WithGrpcServerOptions(opts ...grpc.ServerOption) Option {
	return func(s *Server) {
		s.grpcOpts = append(s.grpcOpts, opts...)
	}
}

func WithGrpcServerUnaryInterceptor(interceptors ...grpc.UnaryServerInterceptor) Option {
	return func(s *Server) {
		s.unaryInterceptors = append(s.unaryInterceptors, interceptors...)
	}
}

func WithGrpcServerStreamInterceptor(interceptors ...grpc.StreamServerInterceptor) Option {
	return func(s *Server) {
		s.streamInterceptors = append(s.streamInterceptors, interceptors...)
	}
}

func WithServiceName(name string) Option {
	return func(s *Server) {
		s.name = name
	}
}

func WithMetadata(md map[string]string) Option {
	return func(s *Server) {
		maps.Copy(s.metadata, md)
	}
}

// WithAutoServiceDiscovery 启用自动服务发现，为每个protobuf服务单独注册。
// 可通过 sdOpts 传入 WithInternalServices() 等服务发现选项。
func WithAutoServiceDiscovery(registries []discover.Registry, sdOpts ...ServiceDiscoveryOption) Option {
	return func(s *Server) {
		s.autoDiscover = true
		s.sdRegistries = registries
		s.sdOpts = sdOpts
	}
}

// WithRegionInfo 设置地域信息，兼容Polaris
func WithRegionInfo(region, zone, campus string) Option {
	return func(s *Server) {
		s.metadata["region"] = region
		s.metadata["zone"] = zone
		s.metadata["campus"] = campus
	}
}

// WithEnvironment 设置环境信息
func WithEnvironment(env string) Option {
	return func(s *Server) {
		s.metadata["environment"] = env
	}
}

// WithWeight 设置服务权重
func WithWeight(weight int) Option {
	return func(s *Server) {
		s.metadata["weight"] = fmt.Sprintf("%d", weight)
	}
}

// WithPriority 设置服务优先级
func WithPriority(priority int) Option {
	return func(s *Server) {
		s.metadata["priority"] = fmt.Sprintf("%d", priority)
	}
}

// WithVersion 将服务版本写入 metadata，注册到注册中心后可见，灰度发布时可用于流量路由。
func WithVersion(version string) Option {
	return func(s *Server) {
		s.metadata["version"] = version
	}
}

// WithTLS 通过证书文件启用 TLS。certFile 和 keyFile 为 PEM 格式文件路径。
func WithTLS(certFile, keyFile string) Option {
	return func(s *Server) {
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			panic(fmt.Sprintf("grpcserver: failed to load TLS key pair: %v", err))
		}
		creds := credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{cert}})
		s.grpcOpts = append(s.grpcOpts, grpc.Creds(creds))
		s.markTLS()
	}
}

// WithTLSConfig 通过自定义 tls.Config 启用 TLS，适合自定义 CA 等场景；mTLS 优先用 WithMTLS。
func WithTLSConfig(cfg *tls.Config) Option {
	return func(s *Server) {
		s.grpcOpts = append(s.grpcOpts, grpc.Creds(credentials.NewTLS(cfg)))
		s.markTLS()
	}
}

// WithGracefulStopTimeout 设置 GracefulStop 的最长等待时间，超时后强制 Stop。
// 默认 30s。
func WithGracefulStopTimeout(d time.Duration) Option {
	return func(s *Server) {
		s.gracefulStopTimeout = d
	}
}

// New create a grpc service with the name
func New(addr string, handler func(*grpc.Server), opts ...Option) *Server {
	s := &Server{
		id:                  uuid.New(),
		name:                "grpc-server",
		metadata:            map[string]string{"kind": "grpc"},
		unaryInterceptors:   make([]grpc.UnaryServerInterceptor, 0),
		streamInterceptors:  make([]grpc.StreamServerInterceptor, 0),
		addr:                addr,
		ready:               make(chan struct{}),
		gracefulStopTimeout: 30 * time.Second,
		Server:              nil,
	}

	// 应用选项
	for _, o := range opts {
		o(s)
	}

	// 默认选项放前面，用户通过 WithGrpcServerOptions 传入的选项在后面可覆盖
	grpcOpts := []grpc.ServerOption{
		grpc.KeepaliveParams(keepalive.ServerParameters{
			MaxConnectionIdle:     time.Minute * 5,
			MaxConnectionAge:      time.Minute * 30,
			MaxConnectionAgeGrace: time.Second * 10,
			Time:                  time.Second * 20,
			Timeout:               time.Second * 10,
		}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             time.Second * 10,
			PermitWithoutStream: true,
		}),
		grpc.StatsHandler(otelgrpc.NewServerHandler()),
	}
	grpcOpts = append(grpcOpts, s.grpcOpts...)

	// recovery 始终作为最外层拦截器，防止 handler panic 导致进程崩溃
	unary := append([]grpc.UnaryServerInterceptor{recovery.UnaryServerInterceptor()}, s.unaryInterceptors...)
	stream := append([]grpc.StreamServerInterceptor{recovery.StreamServerInterceptor()}, s.streamInterceptors...)
	grpcOpts = append(grpcOpts,
		grpc.ChainUnaryInterceptor(unary...),
		grpc.ChainStreamInterceptor(stream...),
	)

	s.Server = grpc.NewServer(grpcOpts...)

	// 自动注册 gRPC Health Check 服务
	s.healthServer = health.NewServer()
	healthpb.RegisterHealthServer(s.Server, s.healthServer)
	s.healthServer.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)

	if handler != nil {
		handler(s.Server)
	}
	return s
}

// Server ..
type Server struct {
	id                 string
	name               string
	metadata           map[string]string
	unaryInterceptors  []grpc.UnaryServerInterceptor
	streamInterceptors []grpc.StreamServerInterceptor

	addr                string
	ready               chan struct{}
	grpcOpts            []grpc.ServerOption
	gracefulStopTimeout time.Duration
	Server              *grpc.Server
	healthServer        *health.Server

	// 服务发现相关字段
	serviceDiscovery *ServiceDiscovery
	autoDiscover     bool
	sdRegistries     []discover.Registry
	sdOpts           []ServiceDiscoveryOption
}

// Start ..
func (s *Server) Start(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return err
	}
	s.addr = ln.Addr().String() //确保随机端口时候 s.addr 值的正确性
	return s.serve(ctx, ln)
}

func (s *Server) serve(ctx context.Context, ln net.Listener) error {
	close(s.ready)

	// 如果启用了自动服务发现
	regCtx, cancelRegistrations := context.WithCancel(ctx)
	defer cancelRegistrations()
	var waitRegistrations func()
	if s.autoDiscover && s.serviceDiscovery == nil && s.sdRegistries != nil {
		s.serviceDiscovery = NewServiceDiscovery(s.Server, s.sdRegistries, s.sdOpts...)
	}
	if s.autoDiscover && s.serviceDiscovery != nil {
		if err := s.serviceDiscovery.DiscoverServices(s.addr, s.metadata); err != nil {
			logger.Error("service discovery failed", "error", err)
		} else {
			wait, err := s.serviceDiscovery.RegisterAllServices(regCtx)
			if err != nil {
				logger.Error("register discovered services failed", "error", err)
			} else {
				waitRegistrations = wait
			}
		}
	}

	serveDone := make(chan struct{})
	var serveErr error
	go func() {
		defer close(serveDone)
		logger.Info("grpc server serve", "addr", s.addr)
		serveErr = s.Server.Serve(ln)
		if serveErr == grpc.ErrServerStopped {
			serveErr = nil
		}
	}()
	select {
	case <-serveDone:
	case <-ctx.Done():
	}
	cancelRegistrations()
	logger.Info("grpc server stopping...")
	s.healthServer.SetServingStatus("", healthpb.HealthCheckResponse_NOT_SERVING)
	if waitRegistrations != nil {
		waitRegistrations()
	}
	stopped := make(chan struct{})
	go func() {
		s.Server.GracefulStop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(s.gracefulStopTimeout):
		logger.Warn("grpc graceful stop timeout, forcing stop",
			"timeout", s.gracefulStopTimeout)
		s.Server.Stop()
		<-stopped
	}
	<-serveDone
	logger.Info("grpc server stopped")
	return serveErr
}

func (s *Server) Ready() <-chan struct{} {
	return s.ready
}

// String ..
func (s *Server) String() string {
	return addr.ParseHostPort(s.addr)
}

func (s *Server) ID() string {
	return s.id
}
func (s *Server) Name() string {
	return s.name
}

func (s *Server) Kind() string {
	return "grpc"
}

func (s *Server) Addr() string {
	return addr.ParseHostPort(s.addr)
}

func (s *Server) Metadata() map[string]string {
	return s.metadata
}
