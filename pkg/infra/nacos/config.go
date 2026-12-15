package nacos

import (
	"fmt"
	"net/url"
	"strings"
	"time"
)

type Config struct {
	Addr []string `mapstructure:"addr"`
	// GrpcPort  uint64   `mapstructure:"grpc_port"`//todo 这里nacos 应该在adds 维度中不好设计
	Namespace string  `mapstructure:"namespace" schema:"namespace"`
	Weight    float64 `mapstructure:"weight" schema:"weight"`
	Username  string  `mapstructure:"username"`
	Password  string  `mapstructure:"password"`
	AppName   string  `mapstructure:"app_name" schema:"app_name"`
	// RequestTimeout 是 Naming SDK 请求超时，非正值使用默认 5 秒。
	RequestTimeout time.Duration `mapstructure:"request_timeout" schema:"request_timeout"`
}

func (c *Config) String() string {
	return buildUniq(c)
}

func buildUniq(c *Config) string {
	var user *url.Userinfo
	if len(c.Username) > 0 {
		user = url.User(c.Username)
		if len(c.Password) > 0 {
			user = url.UserPassword(c.Username, c.Password)
		}
	}
	u := url.URL{
		Scheme:   "nacos",
		User:     user,
		Host:     strings.Join(c.Addr, ","),
		Path:     c.Namespace,
		RawQuery: fmt.Sprintf("app_name=%s&weight=%v", c.AppName, c.Weight),
	}
	return u.String()
}
