// Package nacos 提供 Nacos 命名与配置客户端。
//
// 配置接口只有发布、读取和删除，没有 CAS、TTL 和原子自增，
// 不能实现 pkg/store/kvstore.Store。跨实例的 nonce、计数和幂等请用
// pkg/infra/redis（Redis 与 Valkey）、pkg/infra/etcd 或 pkg/infra/consul。
package nacos

import (
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/nacos-group/nacos-sdk-go/v2/clients"
	"github.com/nacos-group/nacos-sdk-go/v2/clients/naming_client"
	"github.com/nacos-group/nacos-sdk-go/v2/common/constant"
	"github.com/nacos-group/nacos-sdk-go/v2/vo"
)

// DefaultNamingRequestTimeout 是 Naming SDK 的默认请求超时。
const DefaultNamingRequestTimeout = 5 * time.Second

func NewNamingClient(c *Config) (naming_client.INamingClient, error) {
	var serverConfigs []constant.ServerConfig
	for _, address := range c.Addr {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("nacos: invalid address %q: %w", address, err)
		}
		portUint, err := strconv.ParseUint(port, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("nacos: invalid port in address %q: %w", address, err)
		}
		serverConfigs = append(serverConfigs,
			*constant.NewServerConfig(host, portUint,
				constant.WithScheme("http"),
			),
		)
	}
	requestTimeout := c.RequestTimeout
	if requestTimeout <= 0 {
		requestTimeout = DefaultNamingRequestTimeout
	}
	clientOpts := []constant.ClientOption{
		constant.WithNotLoadCacheAtStart(true),
		constant.WithTimeoutMs(uint64(max(1, requestTimeout.Milliseconds()))),
		constant.WithUpdateCacheWhenEmpty(true),
		// constant.WithLogDir("/tmp/nacos/log"),
		// constant.WithCacheDir("/tmp/nacos/cache"),
		// constant.WithLogLevel("info"),
	}
	if len(c.AppName) > 0 {
		clientOpts = append(clientOpts, constant.WithAppName(c.AppName))
	}
	if len(c.Namespace) > 0 {
		clientOpts = append(clientOpts, constant.WithNamespaceId(c.Namespace))
	}
	if len(c.Username) > 0 {
		clientOpts = append(clientOpts, constant.WithUsername(c.Username))
	}
	if len(c.Password) > 0 {
		clientOpts = append(clientOpts, constant.WithPassword(c.Password))
	}
	client, err := clients.NewNamingClient(vo.NacosClientParam{
		ClientConfig:  constant.NewClientConfig(clientOpts...),
		ServerConfigs: serverConfigs,
	})
	if err != nil {
		return nil, fmt.Errorf("nacos naming client: %v", err)
	}
	return client, nil
}
