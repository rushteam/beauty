package grpcclient

import (
	"fmt"
	"log/slog"
	"net/url"
	"strconv"

	"github.com/rushteam/beauty/pkg/service/discover"
	"google.golang.org/grpc/resolver"
	"google.golang.org/grpc/serviceconfig"
)

const discoveryScheme = "beauty-discovery"
const ignoreEmptyUpdatesParam = "ignore_empty_updates"

// discoveryBuilder 是 per-connection 的 resolver.Builder，
// 把 caller 提供的 registry 接入 gRPC 原生 resolver 机制。
// 通过 grpc.WithResolvers(b) 注入，不污染全局 resolver 注册表。
type discoveryBuilder struct {
	registry    discover.Discovery
	serviceName string
	labelFilter *ServiceLabelFilter
	watchOpts   discover.WatchOptions
}

var _ resolver.Builder = (*discoveryBuilder)(nil)

func (b *discoveryBuilder) Scheme() string { return discoveryScheme }

func (b *discoveryBuilder) Build(_ resolver.Target, cc resolver.ClientConn, _ resolver.BuildOptions) (resolver.Resolver, error) {
	var wrapper resolver.ClientConn = cc
	if b.labelFilter != nil {
		wrapper = &filteringClientConn{cc: cc, filter: b.labelFilter}
	}
	r := NewResolverWithOptions(wrapper, b.serviceName, b.registry, b.watchOpts)
	go r.Start()
	return r, nil
}

// ParseResolverWatchOptions 读取并从 URL 移除 resolver 专用参数，供注册中心 URL 解析复用。
func ParseResolverWatchOptions(u *url.URL) (discover.WatchOptions, error) {
	query := u.Query()
	if !query.Has(ignoreEmptyUpdatesParam) {
		return discover.WatchOptions{}, nil
	}
	enabled, err := strconv.ParseBool(query.Get(ignoreEmptyUpdatesParam))
	if err != nil {
		return discover.WatchOptions{}, fmt.Errorf("invalid %s: %w", ignoreEmptyUpdatesParam, err)
	}
	query.Del(ignoreEmptyUpdatesParam)
	u.RawQuery = query.Encode()
	return discover.WatchOptions{IgnoreEmptyUpdates: enabled}, nil
}

// WrapWithFilter 根据 URL 查询参数构建标签过滤器并包装 resolver.ClientConn。
// 如果 URL 中不含过滤参数，直接返回原始 cc。供各 resolver builder 统一使用。
func WrapWithFilter(cc resolver.ClientConn, query map[string][]string) resolver.ClientConn {
	params := make(map[string]string, len(query))
	for k, v := range query {
		if len(v) > 0 {
			params[k] = v[0]
		}
	}
	filter := buildFilterFromParams(params)
	if filter == nil {
		return cc
	}
	return &filteringClientConn{cc: cc, filter: filter}
}

// filteringClientConn 在 UpdateState 前对地址列表应用标签过滤。
// 包装 resolver.ClientConn 而非修改 Resolver，保持 Resolver 通用不变。
type filteringClientConn struct {
	cc     resolver.ClientConn
	filter *ServiceLabelFilter
}

func (f *filteringClientConn) UpdateState(state resolver.State) error {
	filtered := make([]resolver.Address, 0, len(state.Addresses))
	for _, a := range state.Addresses {
		if f.filter.Matches(extractMetadata(a)) {
			filtered = append(filtered, a)
		}
	}
	if len(filtered) == 0 && len(state.Addresses) > 0 {
		slog.Warn("no addresses match label selector; returning empty (fail-closed)",
			"selector", f.filter.String(), "total", len(state.Addresses))
	}
	state.Addresses = filtered
	return f.cc.UpdateState(state)
}

func (f *filteringClientConn) ReportError(err error) { f.cc.ReportError(err) }

func (f *filteringClientConn) NewAddress(addrs []resolver.Address) {
	f.cc.NewAddress(addrs) //nolint:staticcheck
}

func (f *filteringClientConn) ParseServiceConfig(configJSON string) *serviceconfig.ParseResult {
	return f.cc.ParseServiceConfig(configJSON)
}

// extractMetadata 从 resolver.Address.BalancerAttributes 提取 metadata map。
// 标签过滤在 UpdateState 前消费这些 LB 侧属性；原生 pickfirst 会忽略它们。
func extractMetadata(a resolver.Address) map[string]string {
	if a.BalancerAttributes == nil {
		return nil
	}
	if m, ok := a.BalancerAttributes.Value(metadataAttrKey{}).(metadataAttr); ok {
		return map[string]string(m)
	}
	return nil
}
