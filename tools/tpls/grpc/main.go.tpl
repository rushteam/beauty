package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"time"

	"{{.ImportPath}}internal/config"
	"{{.ImportPath}}internal/endpoint/grpc"
	"{{.ImportPath}}internal/infra/conf"
	"{{.ImportPath}}internal/infra/logger"
	"{{.ImportPath}}internal/infra/middleware"

	"github.com/rushteam/beauty"
	"github.com/rushteam/beauty/pkg/service/discover/etcdv3"
	"github.com/rushteam/beauty/pkg/service/grpcserver"
	"github.com/rushteam/beauty/pkg/service/telemetry"
	"go.opentelemetry.io/otel/exporters/stdout/stdoutmetric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	grpcpkg "google.golang.org/grpc"
)

var (
	configPath = flag.String("config", "config/dev/app.yaml", "配置文件路径")
	version    = flag.Bool("version", false, "显示版本信息")
)

// 构建信息（由 Makefile/Dockerfile 通过 -ldflags -X 注入）
var (
	Version   = "dev"
	Commit    = "none"
	BuildTime = "unknown"
)

func main() {
	flag.Parse()

	// 显示版本信息
	if *version {
		fmt.Printf("{{.Name}} gRPC %s (commit %s, built %s)\n", Version, Commit, BuildTime)
		return
	}

	// 加载配置
	cfg := &config.Config{}
	if err := conf.Load(*configPath, cfg); err != nil {
		log.Fatalf("加载配置失败: %v", err)
	}

	// 初始化日志
	slog.SetDefault(logger.New(&cfg.Log))
	slog.Info("启动gRPC服务", "name", cfg.GetAppName(), "version", Version)

	// 创建服务注册器
	registryOption := beauty.WithRegistry(nil)
	if cfg.Registry.Type == "etcd" {
		registryOption = beauty.WithRegistry(etcdv3.NewRegistry(&etcdv3.Config{
			Endpoints: cfg.Registry.Endpoints,
			Prefix:    cfg.Registry.Config["prefix"],
			TTL:       10,
		}))
	}

	// 创建中间件
	middlewares := middleware.New(cfg)

	metricExporter, err := stdoutmetric.New(stdoutmetric.WithPrettyPrint())
	if err != nil {
		log.Fatalf("创建指标导出器失败: %v", err)
	}
	metricReader := sdkmetric.NewPeriodicReader(metricExporter, sdkmetric.WithInterval(5*time.Second))

	// 创建应用
	app := beauty.New(
		// gRPC服务
		beauty.WithService(grpcserver.New(
			cfg.GRPC.Addr,
			func(s *grpcpkg.Server) {
				grpc.RegisterServices(s, cfg)
			},
			append([]grpcserver.Option{
				grpcserver.WithServiceName(cfg.App),
			}, middlewares.GetGrpcServerOptions()...)...,
		)),
		
		// 服务注册
		registryOption,
		
		// 链路追踪
		beauty.WithComponent(telemetry.NewTracer()),
		
		// 指标监控
		beauty.WithComponent(telemetry.NewMetric(telemetry.WithMetricReader(metricReader))),
	)

	// 启动应用
	slog.Info("gRPC服务启动中...", "addr", cfg.GetGRPCAddr())
	if err := app.Start(context.Background()); err != nil {
		slog.Error("gRPC服务启动失败", "error", err)
		log.Fatalln(err)
	}
}
