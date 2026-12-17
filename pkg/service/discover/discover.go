package discover

import (
	"context"
	"time"
)

// InitialFindTimeout 是客户端启动时用于首次 Find 的默认超时。
const InitialFindTimeout = 5 * time.Second

type Registry interface {
	Register(context.Context, Service) (context.CancelFunc, error)
}

// BackgroundRegistry 支持由注册中心在后台完成注册。返回的注销函数必须停止重试，
// 等待正在进行的注册结束，并注销已注册的实例。
type BackgroundRegistry interface {
	Registry
	RegisterInBackground(context.Context, Service) (context.CancelFunc, error)
}

// RegisterService 让支持后台注册的实现自行管理重试，其余实现走同步注册。
func RegisterService(ctx context.Context, registry Registry, service Service) (context.CancelFunc, error) {
	if background, ok := registry.(BackgroundRegistry); ok {
		return background.RegisterInBackground(ctx, service)
	}
	return registry.Register(ctx, service)
}

type Discovery interface {
	Find(ctx context.Context, serviceName string) ([]ServiceInfo, error)
	Watch(ctx context.Context, serviceName string, n Notify) error
}

// RegistryDiscovery 同时具备服务注册和发现能力，大多数注册中心均实现此接口。
type RegistryDiscovery interface {
	Registry
	Discovery
}

type Notify func([]ServiceInfo)
