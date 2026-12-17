// Package consul registers a Consul-backed gRPC name resolver.
// Import this package with a blank identifier to activate the resolver:
//
//	import _ "github.com/rushteam/beauty/pkg/client/grpcclient/resolver/consul"
package consul

import (
	"fmt"

	"github.com/rushteam/beauty/pkg/client/grpcclient"
	consuldisc "github.com/rushteam/beauty/pkg/service/discover/consul"
	"google.golang.org/grpc/resolver"
)

func init() {
	resolver.Register(&builder{})
}

type builder struct{}

func (b *builder) Scheme() string { return "consul" }

func (b *builder) Build(target resolver.Target, cc resolver.ClientConn, _ resolver.BuildOptions) (resolver.Resolver, error) {
	watchOpts, err := grpcclient.ParseResolverWatchOptions(&target.URL)
	if err != nil {
		return nil, err
	}
	reg, err := consuldisc.NewFromURL(target.URL)
	if err != nil {
		return nil, fmt.Errorf("consul resolver: %w", err)
	}
	wrapped := grpcclient.WrapWithFilter(cc, target.URL.Query())
	r := grpcclient.NewResolverWithOptions(wrapped, target.Endpoint(), reg, watchOpts)
	go r.Start()
	return r, nil
}
