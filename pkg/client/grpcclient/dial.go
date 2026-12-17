package grpcclient

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/rushteam/beauty/pkg/service/discover"
	"github.com/rushteam/beauty/pkg/utils/selector"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
)

// DialOption 拨号选项
type DialOption func(*dialConfig)

// dialConfig 拨号配置
type dialConfig struct {
	// 直连模式
	direct bool

	registry           discover.Discovery
	labelFilter        *ServiceLabelFilter
	grpcOpts           []grpc.DialOption
	timeout            time.Duration
	callTimeout        time.Duration
	loadBalancer       string
	ignoreEmptyUpdates *bool

	// 地域过滤
	regions      []string
	zones        []string
	campuses     []string
	environments []string

	// 版本过滤
	versions []string
}

// WithIgnoreEmptyUpdates 在已有地址时过滤 resolver 的空推送，优先于目标 URL 参数。
func WithIgnoreEmptyUpdates(enabled bool) DialOption {
	return func(c *dialConfig) { c.ignoreEmptyUpdates = &enabled }
}

// WithDirect 直连模式，target 直接作为 addr 传给 gRPC，不走服务发现。
// 用法：grpcclient.DialContext(ctx, "127.0.0.1:8080", grpcclient.WithDirect())
func WithDirect() DialOption {
	return func(c *dialConfig) {
		c.direct = true
	}
}

// WithInsecure 明文连接（不加密），通常用于开发或内网可信环境。
func WithInsecure() DialOption {
	return WithGRPCDialOptions(grpc.WithTransportCredentials(insecure.NewCredentials()))
}

// WithRegistry 设置服务注册中心
func WithRegistry(registry discover.Discovery) DialOption {
	return func(c *dialConfig) {
		c.registry = registry
	}
}

// WithLabelFilter 设置标签过滤器
func WithLabelFilter(filter *ServiceLabelFilter) DialOption {
	return func(c *dialConfig) {
		c.labelFilter = filter
	}
}

// WithGRPCDialOptions 设置底层 gRPC 连接选项
func WithGRPCDialOptions(opts ...grpc.DialOption) DialOption {
	return func(c *dialConfig) {
		c.grpcOpts = append(c.grpcOpts, opts...)
	}
}

// WithTimeout 设置连接超时时间
func WithTimeout(timeout time.Duration) DialOption {
	return func(c *dialConfig) {
		c.timeout = timeout
	}
}

// WithCallTimeout 为每次一元调用设置截止时间（调用方 ctx 的截止时间更早时以其为准）。
// 超时返回 gRPC 原生的 codes.DeadlineExceeded，便于按状态码判断是否可重试；
// 需要统计、慢调用告警时改用 pkg/middleware/timeout 的拦截器。
func WithCallTimeout(d time.Duration) DialOption {
	return func(c *dialConfig) {
		c.callTimeout = d
	}
}

func callTimeoutInterceptor(d time.Duration) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		ctx, cancel := context.WithTimeout(ctx, d)
		defer cancel()
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

// WithLoadBalancer 设置负载均衡策略（服务发现模式有效）
func WithLoadBalancer(strategy string) DialOption {
	return func(c *dialConfig) {
		c.loadBalancer = strategy
	}
}

// WithRegionFilter 设置地域过滤
func WithRegionFilter(regions, zones, campuses, environments []string) DialOption {
	return func(c *dialConfig) {
		c.regions = regions
		c.zones = zones
		c.campuses = campuses
		c.environments = environments
	}
}

// WithEnvironment 设置环境过滤
func WithEnvironment(env string) DialOption {
	return func(c *dialConfig) {
		c.environments = []string{env}
	}
}

// WithVersion 只路由到指定版本的实例，用于灰度发布或版本级隔离。
// 服务端需通过 grpcserver.WithVersion("v2") 将版本写入注册信息。
//
//	conn, _ := grpcclient.Dial("etcd://host/svc", grpcclient.WithVersion("v2"))
func WithVersion(version string) DialOption {
	return func(c *dialConfig) {
		c.versions = []string{version}
	}
}

// WithVersionIn 路由到版本在给定集合中的实例，支持同时灰度多个版本。
//
//	conn, _ := grpcclient.Dial("etcd://host/svc", grpcclient.WithVersionIn("v2", "v3"))
func WithVersionIn(versions ...string) DialOption {
	return func(c *dialConfig) {
		c.versions = versions
	}
}

// WithRegion 设置地域过滤
func WithRegion(region string) DialOption {
	return func(c *dialConfig) {
		c.regions = []string{region}
	}
}

// DialContext 统一拨号入口，支持两种模式：
//
//	直连：grpcclient.DialContext(ctx, "127.0.0.1:8080", grpcclient.WithDirect())
//	服务发现：grpcclient.DialContext(ctx, "etcd://127.0.0.1:2379/my-service")
//	          grpcclient.DialContext(ctx, "nacos://127.0.0.1:8848/my-service?env=prod")
func DialContext(ctx context.Context, target string, opts ...DialOption) (*grpc.ClientConn, error) {
	cfg := &dialConfig{
		timeout:      5 * time.Second,
		loadBalancer: "round_robin",
	}
	for _, opt := range opts {
		opt(cfg)
	}
	if cfg.callTimeout > 0 {
		cfg.grpcOpts = append(cfg.grpcOpts, grpc.WithChainUnaryInterceptor(callTimeoutInterceptor(cfg.callTimeout)))
	}

	// 直连模式：target 就是 addr
	if cfg.direct {
		return dialDirect(ctx, target, cfg)
	}

	// xDS 模式：target 形如 xds:///service，由 xDS 控制平面下发端点与负载均衡策略。
	// 需先空导入 github.com/rushteam/beauty/pkg/client/grpcclient/xds 以注册 xds:// resolver，
	// 并通过 GRPC_XDS_BOOTSTRAP / GRPC_XDS_BOOTSTRAP_CONFIG 提供引导配置。
	if isXDSTarget(target) {
		return dialXDS(target, cfg)
	}

	// 服务发现模式
	return dialWithDiscovery(ctx, target, cfg)
}

// isXDSTarget 判断 target 是否为 xDS 方案（xds:///service）。
func isXDSTarget(target string) bool {
	return strings.HasPrefix(target, "xds:")
}

// dialXDS xDS 模式：target 原样交给 gRPC 内置的 xds resolver 处理。
// 端点发现与负载均衡均由控制平面下发，故本地不设 loadBalancingPolicy，
// 也不应用 WithRegistry / 标签过滤（这些仅服务发现模式有效）。
// 传输凭证需由调用方提供：明文用 grpcclient.WithInsecure()，
// mTLS 用 grpcclient/xds.WithCredentials()。
func dialXDS(target string, cfg *dialConfig) (*grpc.ClientConn, error) {
	opts := standardDialOpts()
	opts = append(opts, cfg.grpcOpts...)
	return grpc.NewClient(target, opts...)
}

// Dial 不需要 context 的简化版本
func Dial(target string, opts ...DialOption) (*grpc.ClientConn, error) {
	return DialContext(context.Background(), target, opts...)
}

// dialDirect 直连模式
func dialDirect(ctx context.Context, addr string, cfg *dialConfig) (*grpc.ClientConn, error) {
	dialCtx := ctx
	if cfg.timeout > 0 {
		var cancel context.CancelFunc
		dialCtx, cancel = context.WithTimeout(ctx, cfg.timeout)
		defer cancel()
	}

	var dOpts []directOption
	dOpts = append(dOpts, withDirectAddr(addr))
	if len(cfg.grpcOpts) > 0 {
		dOpts = append(dOpts, withDirectDialOpts(cfg.grpcOpts...))
	}
	if cfg.loadBalancer != "" {
		dOpts = append(dOpts, withDirectBalancingPolicy(cfg.loadBalancer))
	}

	c, err := newDirectClient(dOpts...)
	if err != nil {
		return nil, err
	}
	if err := waitDirectConnReady(dialCtx, c.ClientConn); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c.ClientConn, nil
}

func waitDirectConnReady(ctx context.Context, conn *grpc.ClientConn) error {
	conn.Connect()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		state := conn.GetState()
		if state == connectivity.Ready {
			return nil
		}
		if !conn.WaitForStateChange(ctx, state) {
			return ctx.Err()
		}
	}
}

// dialWithDiscovery 通过 gRPC 原生 resolver 机制接入服务发现，实现地址动态更新。
//
// 旧实现使用 ServiceDiscoveryClient.GetClient() 获取一次性连接，Watch 循环未启动，
// 上游 Pod 重启/迁移后连接失效。新实现注册 per-connection resolver.Builder，由 gRPC
// 原生管理 SubConn 池、地址更新和重连。
//
// ServiceDiscoveryClient 仍保留用于高级场景（自定义重试、熔断等）。
func dialWithDiscovery(_ context.Context, target string, cfg *dialConfig) (*grpc.ClientConn, error) {
	serviceName, registry, params, err := parseTarget(target)
	if err != nil {
		return nil, fmt.Errorf("invalid target %s: %w", target, err)
	}

	if cfg.registry != nil {
		registry = cfg.registry
	}

	if registry == nil {
		return nil, fmt.Errorf("no registry for target %s; use WithRegistry() or provide a registry URL (etcd://, nacos://, ...)", target)
	}

	filter := buildLabelFilter(cfg, params)
	ignoreEmpty := params[ignoreEmptyUpdatesParam] == "true"
	if cfg.ignoreEmptyUpdates != nil {
		ignoreEmpty = *cfg.ignoreEmptyUpdates
	}

	b := &discoveryBuilder{
		registry:    registry,
		serviceName: serviceName,
		labelFilter: filter,
		watchOpts:   discover.WatchOptions{IgnoreEmptyUpdates: ignoreEmpty},
	}

	grpcTarget := fmt.Sprintf("%s:///%s", discoveryScheme, serviceName)
	opts := standardDialOpts()
	opts = append(opts,
		grpc.WithResolvers(b),
		grpc.WithDefaultServiceConfig(fmt.Sprintf(`{"loadBalancingPolicy":"%s"}`, cfg.loadBalancer)),
	)
	opts = append(opts, cfg.grpcOpts...)

	return grpc.NewClient(grpcTarget, opts...)
}

// buildLabelFilter 从 dialConfig 和 URL 参数构建标签过滤器。
func buildLabelFilter(cfg *dialConfig, params map[string]string) *ServiceLabelFilter {
	if cfg.labelFilter == nil && len(params) > 0 {
		cfg.labelFilter = buildFilterFromParams(params)
	}
	if cfg.labelFilter == nil && (len(cfg.regions) > 0 || len(cfg.zones) > 0 ||
		len(cfg.campuses) > 0 || len(cfg.environments) > 0 || len(cfg.versions) > 0) {
		cfg.labelFilter = NewLabelFilter().
			WithRegionIn(cfg.regions...).
			WithZoneIn(cfg.zones...).
			WithCampusIn(cfg.campuses...).
			WithEnvironmentIn(cfg.environments...).
			WithVersionIn(cfg.versions...)
	} else if cfg.labelFilter != nil && len(cfg.versions) > 0 {
		cfg.labelFilter.WithVersionIn(cfg.versions...)
	}
	return cfg.labelFilter
}

// loadBalancerToStrategy 将字符串策略名映射为 LoadBalanceStrategy
func loadBalancerToStrategy(lb string) LoadBalanceStrategy {
	switch lb {
	case "random":
		return Random
	case "weighted_round_robin":
		return WeightedRoundRobin
	case "least_connections":
		return LeastConnections
	default:
		return RoundRobin
	}
}

// parseTarget 解析目标地址，返回服务名、注册中心、URL 查询参数
func parseTarget(target string) (serviceName string, registry discover.Discovery, params map[string]string, err error) {
	u, err := url.Parse(target)
	if err != nil {
		return "", nil, nil, err
	}

	serviceName = strings.TrimPrefix(u.Path, "/")
	if serviceName == "" {
		serviceName = u.Host
	}

	params = make(map[string]string)
	for k, v := range u.Query() {
		if len(v) > 0 {
			params[k] = v[0]
		}
	}
	watchOpts, err := ParseResolverWatchOptions(u)
	if err != nil {
		return "", nil, nil, err
	}
	if watchOpts.IgnoreEmptyUpdates {
		params[ignoreEmptyUpdatesParam] = "true"
	}

	registry, err = createRegistryFromScheme(u.Scheme, u)
	if err != nil {
		return "", nil, nil, fmt.Errorf("failed to create registry for scheme %s: %w", u.Scheme, err)
	}

	return serviceName, registry, params, nil
}

// buildFilterFromParams 从 URL 查询参数构建标签过滤器。
//
// 采用白名单设计:只识别明确的过滤参数,绝不把"其余所有 query 参数"当成标签。
// 这样标签过滤与注册中心/连接配置键(codec、token、ttl…)彻底隔离,不会相互污染
// (历史上 ?codec=gozero 曾被误当成 metadata["codec"] 标签,把 metadata 为空的
// go-zero 实例全部滤掉)。
//
// 识别的参数:
//   - env / environment:环境过滤;
//   - region / zone / campus:地域过滤(逗号分隔多值);
//   - version:版本过滤(逗号分隔多值);
//   - selector(别名 labels / label):Kubernetes 风格的 label selector 表达式,
//     见 parseSelectorInto。例如 ?selector=tenant=acme,version in (v2,v3),!deprecated。
func buildFilterFromParams(params map[string]string) *ServiceLabelFilter {
	filter := NewLabelFilter()
	hasFilter := false

	if env := params["env"]; env != "" {
		filter = filter.WithEnvironmentIn(env)
		hasFilter = true
	}
	if env := params["environment"]; env != "" {
		filter = filter.WithEnvironmentIn(env)
		hasFilter = true
	}
	if region := params["region"]; region != "" {
		filter = filter.WithRegionIn(strings.Split(region, ",")...)
		hasFilter = true
	}
	if zone := params["zone"]; zone != "" {
		filter = filter.WithZoneIn(strings.Split(zone, ",")...)
		hasFilter = true
	}
	if campus := params["campus"]; campus != "" {
		filter = filter.WithCampusIn(strings.Split(campus, ",")...)
		hasFilter = true
	}
	if version := params["version"]; version != "" {
		filter = filter.WithVersionIn(strings.Split(version, ",")...)
		hasFilter = true
	}
	if parseSelectorInto(filter, params["selector"], params["labels"], params["label"]) {
		hasFilter = true
	}

	if !hasFilter {
		return nil
	}
	return filter
}

// setBasedSelectorRe 匹配集合算子:`key in (a,b)` / `key notin (a,b)`。
var setBasedSelectorRe = regexp.MustCompile(`^(\S+)\s+(in|notin)\s*\((.*)\)$`)

// parseSelectorInto 解析 Kubernetes 风格的 label selector 字符串并追加到 filter。
// 多个条件以逗号分隔(括号内的逗号不作分隔),支持等值与集合两类算子:
//
//	key=value / key==value    等值匹配
//	key!=value                不等匹配
//	key in (v1,v2)            值在集合中
//	key notin (v1,v2)         值不在集合中
//	key                       标签存在
//	!key                      标签不存在
//
// 例:tenant=acme,version in (v2,v3),!deprecated
//
// sources 允许传入多个来源(selector / labels / label 别名),依次合并。
// 返回是否追加了任意条件。畸形片段(空键等)被静默忽略。
func parseSelectorInto(filter *ServiceLabelFilter, sources ...string) bool {
	applied := false
	for _, s := range sources {
		for _, term := range splitSelectorTerms(s) {
			term = strings.TrimSpace(term)
			if term == "" {
				continue
			}

			// 集合算子:key in (...) / key notin (...)
			if m := setBasedSelectorRe.FindStringSubmatch(term); m != nil {
				key := strings.TrimSpace(m[1])
				op := selector.FilterOpIn
				if strings.EqualFold(m[2], "notin") {
					op = selector.FilterOpNotIn
				}
				vals := splitSelectorValues(m[3])
				if key != "" && len(vals) > 0 {
					filter.WithExpression(key, op, vals...)
					applied = true
				}
				continue
			}

			// 不等:key!=value
			if k, v, ok := strings.Cut(term, "!="); ok {
				if k = strings.TrimSpace(k); k != "" {
					filter.WithExpression(k, selector.FilterOpNotEquals, strings.TrimSpace(v))
					applied = true
				}
				continue
			}

			// 等值:key=value 或 key==value
			if idx := strings.IndexByte(term, '='); idx >= 0 {
				k := strings.TrimSpace(term[:idx])
				v := term[idx+1:]
				v = strings.TrimPrefix(v, "=") // 兼容 ==
				if k != "" {
					filter.WithExpression(k, selector.FilterOpEquals, strings.TrimSpace(v))
					applied = true
				}
				continue
			}

			// 存在 / 不存在:key / !key
			if rest, ok := strings.CutPrefix(term, "!"); ok {
				if key := strings.TrimSpace(rest); key != "" {
					filter.WithExpression(key, selector.FilterOpNotExist)
					applied = true
				}
			} else {
				filter.WithExpression(term, selector.FilterOpExists)
				applied = true
			}
		}
	}
	return applied
}

// splitSelectorTerms 按逗号切分 selector,但忽略括号内的逗号(集合值分隔)。
func splitSelectorTerms(s string) []string {
	if s == "" {
		return nil
	}
	var terms []string
	depth, start := 0, 0
	for i, r := range s {
		switch r {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				terms = append(terms, s[start:i])
				start = i + 1
			}
		}
	}
	return append(terms, s[start:])
}

// splitSelectorValues 解析集合算子括号内的值列表。
func splitSelectorValues(s string) []string {
	var vals []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			vals = append(vals, v)
		}
	}
	return vals
}

func getDefaultRegistry() discover.Discovery {
	return nil
}

// createRegistryFromScheme 使用插件机制创建注册中心
func createRegistryFromScheme(scheme string, targetURL *url.URL) (discover.Discovery, error) {
	switch scheme {
	case "beauty":
		return getDefaultRegistry(), nil
	default:
		manager := discover.GetManager()
		return manager.CreateRegistryFromURL(targetURL)
	}
}
