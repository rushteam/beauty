package nacos

import (
	"net/url"
	"reflect"
	"strings"
	"time"

	"github.com/gorilla/schema"
	"github.com/rushteam/beauty/pkg/service/discover"
)

type Config struct {
	Addr      []string `mapstructure:"addr"`
	Cluster   string   `mapstructure:"cluster" schema:"cluster"`
	Group     string   `mapstructure:"group" schema:"group"`
	Namespace string   `mapstructure:"namespace" schema:"namespace"`
	Weight    float64  `mapstructure:"weight" schema:"weight"`
	Username  string   `mapstructure:"username"`
	Password  string   `mapstructure:"password"`
	AppName   string   `mapstructure:"app_name" schema:"app_name"`

	// DiscoveryIdleTimeout 是发现客户端最后一次释放后的空闲回收时间，非正值使用默认 90 秒。
	// URL 方式使用：nacos://host/svc?discovery_idle_timeout=30s
	DiscoveryIdleTimeout time.Duration `mapstructure:"discovery_idle_timeout" schema:"discovery_idle_timeout"`

	// RequestTimeout 是注册和发现使用的 Naming SDK 请求超时，默认 5 秒。
	RequestTimeout time.Duration `mapstructure:"request_timeout" schema:"request_timeout"`
	// DiscoveryReconnectGrace 是反复出现断连错误后允许更换 client 的最短时间，默认 5 秒。
	DiscoveryReconnectGrace time.Duration `mapstructure:"discovery_reconnect_grace" schema:"discovery_reconnect_grace"`
	// DiscoveryErrorMaxGap 是连接错误仍视为同一轮故障的最大间隔，默认 30 秒。
	DiscoveryErrorMaxGap time.Duration `mapstructure:"discovery_error_max_gap" schema:"discovery_error_max_gap"`
	// DisableDiscoveryClientReplacement 为 true 时由 SDK 自行恢复断连。
	DisableDiscoveryClientReplacement bool `mapstructure:"disable_discovery_client_replacement" schema:"disable_discovery_client_replacement"`

	// WatchRetryInitial、WatchRetryMax 和 WatchRetryResetAfter 配置 WatchLoop 的重订阅退避。
	// 默认首次等待 200ms，上限 8s，单次 Watch 超过上限后重置退避。
	WatchRetryInitial    time.Duration `mapstructure:"watch_retry_initial" schema:"watch_retry_initial"`
	WatchRetryMax        time.Duration `mapstructure:"watch_retry_max" schema:"watch_retry_max"`
	WatchRetryResetAfter time.Duration `mapstructure:"watch_retry_reset_after" schema:"watch_retry_reset_after"`

	// RegisterRetryInitial 和 RegisterRetryMax 配置后台注册退避，默认 1s 和 30s。
	// 退避带抖动，实际等待时间为退避值的一半到全量。
	RegisterRetryInitial time.Duration `mapstructure:"register_retry_initial" schema:"register_retry_initial"`
	RegisterRetryMax     time.Duration `mapstructure:"register_retry_max" schema:"register_retry_max"`

	// Codec 自定义过滤策略，用于兼容其他框架的服务实例。
	// 为 nil 时使用 beauty 原生格式（仅接受 kind="grpc"）。
	Codec discover.Codec `mapstructure:"-" schema:"-"`

	// CodecName 通过名称引用已注册的 Codec（discover.RegisterCodec）。
	// URL 方式使用：nacos://host/svc?codec=accept_all
	// 优先级：Codec > CodecName > 默认 beauty。
	CodecName string `mapstructure:"codec_name" schema:"codec"`
}

func (c *Config) effectiveCodec() discover.Codec {
	if c != nil && c.Codec != nil {
		return c.Codec
	}
	if c != nil && c.CodecName != "" {
		if codec, ok := discover.GetCodec(c.CodecName); ok {
			return codec
		}
	}
	return discover.NewBeautyCodec()
}

func NewFromURL(u url.URL) (*Registry, error) {
	c := &Config{}
	c.Addr = strings.Split(u.Host, ",")
	c.Weight = 100
	c.AppName = "beauty"
	if u.User != nil {
		c.Username = u.User.Username()
		c.Password, _ = u.User.Password()
	}
	decoder := schema.NewDecoder()
	decoder.RegisterConverter(time.Duration(0), func(value string) reflect.Value {
		duration, err := time.ParseDuration(value)
		if err != nil {
			return reflect.Value{}
		}
		return reflect.ValueOf(duration)
	})
	if err := decoder.Decode(c, u.Query()); err != nil {
		return nil, err
	}
	return NewRegistry(c), nil
}
