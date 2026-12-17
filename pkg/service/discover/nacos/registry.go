package nacos

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nacos-group/nacos-sdk-go/v2/clients/naming_client"
	"github.com/nacos-group/nacos-sdk-go/v2/model"
	"github.com/nacos-group/nacos-sdk-go/v2/vo"

	"github.com/rushteam/beauty/pkg/infra/nacos"
	"github.com/rushteam/beauty/pkg/resilience/backoff"
	"github.com/rushteam/beauty/pkg/service/discover"
	"github.com/rushteam/beauty/pkg/service/discover/internal/clientpool"
	"github.com/rushteam/beauty/pkg/service/logger"
	"github.com/rushteam/beauty/pkg/utils/addr"
)

var _ discover.RegistryDiscovery = (*Registry)(nil)
var _ discover.BackgroundRegistry = (*Registry)(nil)

const (
	discoveryReconnectGrace = 5 * time.Second
	discoveryErrorMaxGap    = 30 * time.Second
)

var (
	newNamingClient               = nacos.NewNamingClient
	errDiscoveryClientInvalidated = errors.New("nacos discovery client invalidated")

	// discoveryClients 按连接配置共享 Find/Watch 使用的 naming client，
	// 最后一个使用方释放并闲置超时后 CloseClient。
	discoveryClients = clientpool.New(clientpool.DefaultIdleTimeout, func(c *discoveryClient) {
		c.CloseClient()
	})
)

// NewRegistry 创建 Registry。Registry 本身不持有连接：发现侧客户端在 Find/Watch
// 期间从共享池借用，注册侧客户端由 Register 创建、在注销时关闭，因此无需 Close。
func NewRegistry(c *Config) *Registry {
	return &Registry{
		c:     c,
		codec: c.effectiveCodec(),
	}
}

type Registry struct {
	c     *Config
	codec discover.Codec
}

// WatchRetryPolicy 将 Nacos 注册发现配置中的退避参数应用到 discover.WatchLoop。
func (r *Registry) WatchRetryPolicy() discover.WatchRetryPolicy {
	return discover.WatchRetryPolicy{
		Initial:    r.c.WatchRetryInitial,
		Max:        r.c.WatchRetryMax,
		ResetAfter: r.c.WatchRetryResetAfter,
	}
}

func (r *Registry) requestTimeout() time.Duration {
	if r.c.RequestTimeout <= 0 {
		return nacos.DefaultNamingRequestTimeout
	}
	return time.Duration(max(1, r.c.RequestTimeout.Milliseconds())) * time.Millisecond
}

func (r *Registry) newClient() (naming_client.INamingClient, error) {
	client, err := newNamingClient(&nacos.Config{
		Addr:           r.c.Addr,
		Namespace:      r.c.Namespace,
		Weight:         r.c.Weight,
		Username:       r.c.Username,
		Password:       r.c.Password,
		AppName:        r.c.AppName,
		RequestTimeout: r.requestTimeout(),
	})
	if err != nil {
		return nil, fmt.Errorf("nacos naming client error: %w", err)
	}
	return client, nil
}

type discoveryClient struct {
	naming_client.INamingClient
	reconnectGrace            time.Duration
	errorMaxGap               time.Duration
	replacementDisabled       bool
	failureMu                 sync.Mutex
	firstFailure, lastFailure time.Time
}

// recordDiscoveryError 给 SDK 留出重连时间，仅在多次调用持续观察到连接异常时换 client。
func recordDiscoveryError(lease *clientpool.Lease[*discoveryClient], err error) bool {
	if !strings.Contains(strings.ToLower(err.Error()), "client not connected, current status:unhealthy") {
		return false
	}
	client := lease.Client()
	if client.replacementDisabled {
		return true
	}
	client.failureMu.Lock()
	now := time.Now()
	if client.lastFailure.IsZero() || now.Sub(client.lastFailure) > client.errorMaxGap {
		client.firstFailure = now
	}
	client.lastFailure = now
	sustained := now.Sub(client.firstFailure) >= client.reconnectGrace
	client.failureMu.Unlock()
	if sustained && lease.Invalidate() {
		logger.Warn("nacos discovery client invalidated after repeated connection errors", slog.Any("err", err))
	}
	return true
}

func (r *Registry) acquireDiscoveryClient() (*clientpool.Lease[*discoveryClient], error) {
	idleTimeout := r.c.DiscoveryIdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = clientpool.DefaultIdleTimeout
	}
	reconnectGrace := r.c.DiscoveryReconnectGrace
	if reconnectGrace <= 0 {
		reconnectGrace = discoveryReconnectGrace
	}
	errorMaxGap := r.c.DiscoveryErrorMaxGap
	if errorMaxGap <= 0 {
		errorMaxGap = discoveryErrorMaxGap
	}
	replacementDisabled := r.c.DisableDiscoveryClientReplacement
	key := strings.Join([]string{
		strings.Join(r.c.Addr, ","), r.c.Namespace, r.c.Username, r.c.Password, r.c.AppName, idleTimeout.String(),
		r.requestTimeout().String(), reconnectGrace.String(), errorMaxGap.String(), strconv.FormatBool(replacementDisabled),
	}, "\x00")
	return discoveryClients.AcquireLease(key, idleTimeout, func() (*discoveryClient, error) {
		client, err := r.newClient()
		if err != nil {
			return nil, err
		}
		return &discoveryClient{
			INamingClient:       client,
			reconnectGrace:      reconnectGrace,
			errorMaxGap:         errorMaxGap,
			replacementDisabled: replacementDisabled,
		}, nil
	})
}

// Register 为每个实例使用独立的 naming client，返回的注销函数会在注销后关闭该 client。
func (r *Registry) Register(ctx context.Context, info discover.Service) (context.CancelFunc, error) {
	if err := ctx.Err(); err != nil {
		return func() {}, err
	}
	param, err := r.registrationParam(info)
	if err != nil {
		return func() {}, err
	}
	return r.registerInstance(info, param)
}

// RegisterInBackground 持续退避重试，直到注册成功或 ctx 取消。
// 注销时先等正在执行的 SDK 调用结束，避免停服后有迟到的注册成功。
func (r *Registry) RegisterInBackground(ctx context.Context, info discover.Service) (context.CancelFunc, error) {
	param, err := r.registrationParam(info)
	if err != nil {
		return func() {}, err
	}
	initial, limit := r.c.RegisterRetryInitial, r.c.RegisterRetryMax
	if initial <= 0 {
		initial = time.Second
	}
	if limit <= 0 {
		limit = 30 * time.Second
	}
	retry := backoff.New(backoff.WithBase(initial), backoff.WithMax(limit), backoff.WithJitter(backoff.JitterEqual))
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	var deregister context.CancelFunc
	go func() {
		defer close(done)
		for attempt := 0; ctx.Err() == nil; attempt++ {
			stop, err := r.registerInstance(info, param)
			if err == nil {
				deregister = stop
				return
			}
			delay := retry.Duration(attempt)
			logger.Warn("nacos registration failed, retrying",
				slog.String("service", param.ServiceName), slog.Any("err", err), slog.Duration("backoff", delay))
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
	return sync.OnceFunc(func() {
		cancel()
		<-done
		if deregister != nil {
			deregister()
		}
	}), nil
}

func (r *Registry) registrationParam(info discover.Service) (vo.RegisterInstanceParam, error) {
	name := info.Name()
	if name == "" {
		return vo.RegisterInstanceParam{}, errors.New("nacos register: service name is empty")
	}
	host, port := addr.ParseHostAndPort(info.Addr())
	portUint, err := strconv.ParseUint(port, 10, 64)
	if err != nil {
		return vo.RegisterInstanceParam{}, fmt.Errorf("nacos register: invalid port %q for service %s: %w", port, name, err)
	}

	// 构建注册元数据：copy 一份避免修改调用方原始 map，并自动注入网关兼容字段。
	// "protocol" 字段供 Higress 等云原生网关识别后端协议（HTTP/GRPC/HTTPS/GRPCS，
	// 见 higress registry/nacos/v2/watcher.go generateServiceEntry）。
	// 服务端可通过 WithMetadata 显式设置 "protocol" 来覆盖自动推断。
	meta := make(map[string]string)
	maps.Copy(meta, info.Metadata())
	if _, ok := meta["kind"]; !ok {
		meta["kind"] = info.Kind()
	}
	if _, ok := meta[discover.MetaProtocol]; !ok {
		meta[discover.MetaProtocol] = discover.GatewayProtocol(info.Kind(), meta)
	}

	return vo.RegisterInstanceParam{
		Ip:          host,
		Port:        portUint,
		Weight:      r.c.Weight,
		Enable:      true,
		Healthy:     true,
		Metadata:    meta,
		ServiceName: name,
		ClusterName: r.c.Cluster,
		GroupName:   r.c.Group,
		Ephemeral:   true,
	}, nil
}

func (r *Registry) registerInstance(info discover.Service, param vo.RegisterInstanceParam) (context.CancelFunc, error) {
	registerClient, err := r.newClient()
	if err != nil {
		return func() {}, err
	}
	ok, err := registerClient.RegisterInstance(param)
	if err != nil || !ok {
		registerClient.CloseClient()
		if err == nil {
			return func() {}, fmt.Errorf("nacos RegisterInstance failed for service %s: SDK returned false", info.Name())
		}
		return func() {}, fmt.Errorf("nacos RegisterInstance failed for service %s: %w", info.Name(), err)
	}
	logger.Info("nacos RegisterInstance success",
		slog.String("svc.id", info.ID()),
		slog.String("svc.name", info.Name()),
		slog.String("svc.addr", info.Addr()),
		slog.Any("svc.meta", param.Metadata),
	)
	return func() {
		defer registerClient.CloseClient()
		_, err := registerClient.DeregisterInstance(vo.DeregisterInstanceParam{
			Ip:          param.Ip,
			Port:        param.Port,
			ServiceName: param.ServiceName,
			Cluster:     param.ClusterName,
			GroupName:   param.GroupName,
			Ephemeral:   param.Ephemeral,
		})
		if err != nil {
			logger.Error("nacos DeregisterInstance failed",
				slog.Any("err", err),
				slog.String("svc.id", info.ID()),
				slog.String("svc.name", info.Name()),
				slog.String("svc.addr", info.Addr()),
				slog.Any("svc.meta", info.Metadata()),
			)
			return
		}
		logger.Info("nacos DeregisterInstance success",
			slog.String("svc.id", info.ID()),
			slog.String("svc.name", info.Name()),
			slog.String("svc.addr", info.Addr()),
			slog.Any("svc.meta", info.Metadata()),
		)
	}, nil
}

func (r *Registry) selectInstances(client naming_client.INamingClient, serviceName string) ([]model.Instance, error) {
	instances, err := client.SelectInstances(vo.SelectInstancesParam{
		ServiceName: serviceName,
		Clusters:    []string{r.c.Cluster},
		GroupName:   r.c.Group,
		HealthyOnly: true,
	})
	// SDK 将合法的空实例列表作为错误返回。
	if err != nil && err.Error() == "instance list is empty!" {
		return nil, nil
	}
	return instances, err
}

func (r *Registry) Find(ctx context.Context, serviceName string) ([]discover.ServiceInfo, error) {
	lease, err := r.acquireDiscoveryClient()
	if err != nil {
		return nil, err
	}
	defer lease.Release()
	instances, err := r.selectInstances(lease.Client(), serviceName)
	if err != nil {
		recordDiscoveryError(lease, err)
		return nil, fmt.Errorf("nacos SelectInstances failed for service %s: %w", serviceName, err)
	}
	return r.filterInstances(instances), nil
}

func (r *Registry) Watch(ctx context.Context, serviceName string, update discover.Notify) error {
	lease, err := r.acquireDiscoveryClient()
	if err != nil {
		return err
	}
	defer lease.Release()
	registryClient := lease.Client()
	// 连接异常交给 WatchLoop 退避，其他初始查询错误仍可继续订阅。
	if services, err := r.selectInstances(registryClient, serviceName); err == nil {
		update(r.filterInstances(services))
	} else {
		if recordDiscoveryError(lease, err) {
			return err
		}
		logger.Warn("nacos SelectInstances failed", slog.String("service", serviceName), slog.Any("err", err))
	}

	// 订阅回调，用于 Unsubscribe 时匹配
	subscribeCallback := func(services []model.Instance, err error) {
		select {
		case <-ctx.Done():
			return
		case <-lease.Invalidated():
			return
		default:
		}
		if err != nil {
			recordDiscoveryError(lease, err)
			logger.Warn("nacos service update error", slog.Any("err", err))
			return
		}
		filtered := r.filterInstances(services)
		logger.Info("nacos service update",
			slog.String("service", serviceName),
			slog.Int("total", len(services)),
			slog.Int("available", len(filtered)))
		update(filtered)
	}

	// Nacos 是事件/回调模型：Subscribe 注册回调后立即返回。
	// 但上层 resolver 把 Watch 当成长阻塞调用（见 pkg/client/grpcclient/resolver.go
	// Resolver.Start），只在 ctx 取消或后端断连时才应返回；若 Watch 订阅完立即返回
	// nil，resolver 会误判为“异常断连”并不断重订阅。订阅后等待 ctx 取消或 client 失效。
	// Subscribe/Unsubscribe 使用同一个 param（同一回调闭包），保证取消订阅精确匹配。
	param := &vo.SubscribeParam{
		ServiceName:       serviceName,
		Clusters:          []string{r.c.Cluster},
		GroupName:         r.c.Group,
		SubscribeCallback: subscribeCallback,
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-lease.Invalidated():
		return errDiscoveryClientInvalidated
	default:
	}
	if err := registryClient.Subscribe(param); err != nil {
		recordDiscoveryError(lease, err)
		// SDK 在发请求之前先添加回调，订阅失败也需要清理仍在池中的 client。
		select {
		case <-lease.Invalidated():
		default:
			_ = registryClient.Unsubscribe(param)
		}
		return err
	}
	select {
	case <-ctx.Done():
	case <-lease.Invalidated():
		return errDiscoveryClientInvalidated
	}
	if err := registryClient.Unsubscribe(param); err != nil {
		logger.Warn("nacos Unsubscribe failed", slog.String("service", serviceName), slog.Any("err", err))
	}
	return ctx.Err()
}

func (r *Registry) filterInstances(services []model.Instance) []discover.ServiceInfo {
	var ss []discover.ServiceInfo
	for _, v := range services {
		if !v.Healthy {
			logger.Debug("nacos instance skipped: not healthy", slog.String("id", v.InstanceId))
			continue
		}
		if !v.Enable {
			logger.Debug("nacos instance skipped: not enabled", slog.String("id", v.InstanceId))
			continue
		}
		if v.Weight <= 0 {
			logger.Debug("nacos instance skipped: weight<=0", slog.String("id", v.InstanceId))
			continue
		}
		if v.Metadata == nil {
			v.Metadata = make(map[string]string)
		}
		info := discover.ServiceInfo{
			ID:       v.InstanceId,
			Name:     v.ServiceName,
			Addr:     net.JoinHostPort(v.Ip, fmt.Sprintf("%d", v.Port)),
			Metadata: v.Metadata,
		}
		if !r.codec.Accept(info) {
			logger.Debug("nacos instance skipped: not accepted by codec", slog.String("id", v.InstanceId))
			continue
		}
		ss = append(ss, info)
	}
	sort.Slice(ss, func(i, j int) bool {
		if ss[i].Name == ss[j].Name {
			return ss[i].ID < ss[j].ID
		}
		return ss[i].Name < ss[j].Name
	})
	return ss
}
