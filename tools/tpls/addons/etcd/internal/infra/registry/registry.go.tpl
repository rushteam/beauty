package registry

import (
	"os"

	"github.com/rushteam/beauty/pkg/service/discover"
	"github.com/rushteam/beauty/pkg/service/discover/etcdv3"
	{{if eq .Template "clean"}}"{{.ImportPath}}internal/infra/config"
	{{else}}"{{.ImportPath}}internal/config"
	{{end}}
)

// New 根据配置创建 etcd 注册器。省略 registry.type 时不注册服务。
func New(cfg *config.Config) discover.Registry {
	if cfg.Registry.Type != "etcd" {
		return nil
	}
	endpoints := cfg.Registry.Endpoints
	if endpoint := os.Getenv("BEAUTY_ETCD_ENDPOINT"); endpoint != "" {
		endpoints = []string{endpoint}
	}
	r := etcdv3.NewRegistry(&etcdv3.Config{
		Endpoints: endpoints,
		Prefix:    cfg.Registry.Config["prefix"],
	})
	if r == nil {
		return nil
	}
	return r
}
