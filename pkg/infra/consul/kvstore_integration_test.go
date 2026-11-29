//go:build integration

package consul_test

import (
	"context"
	"testing"
	"time"

	"github.com/hashicorp/consul/api"

	beautyconsul "github.com/rushteam/beauty/pkg/infra/consul"
)

func TestIntegration_Store(t *testing.T) {
	client, err := api.NewClient(&api.Config{Address: consulAddr(t)})
	if err != nil {
		t.Fatal(err)
	}
	s := beautyconsul.NewStore(client, beautyconsul.WithStoreKeyPrefix("beauty-test/kv/"))
	ctx := context.Background()
	key := "k-" + time.Now().Format("150405.000000")
	t.Cleanup(func() {
		s.Delete(ctx, key)
		s.Delete(ctx, key+"-nx")
	})

	if v, err := s.Incr(ctx, key, 3, 5*time.Second); err != nil || v != 3 {
		t.Fatalf("incr#1 = %d, %v", v, err)
	}
	if v, err := s.Incr(ctx, key, 2, 5*time.Second); err != nil || v != 5 {
		t.Fatalf("incr#2 = %d, %v", v, err)
	}
	if got, ok, err := s.GetInt(ctx, key); err != nil || !ok || got != 5 {
		t.Fatalf("getint = %d, %v, %v", got, ok, err)
	}
	if d, ok, err := s.TTL(ctx, key); err != nil || !ok || d <= 0 || d > 5*time.Second {
		t.Fatalf("ttl = %v, %v, %v", d, ok, err)
	}
	if ok, err := s.SetNX(ctx, key+"-nx", []byte("a"), time.Minute); err != nil || !ok {
		t.Fatalf("setnx#1 = %v, %v", ok, err)
	}
	if ok, err := s.SetNX(ctx, key+"-nx", []byte("b"), time.Minute); err != nil || ok {
		t.Fatalf("setnx#2 = %v, %v", ok, err)
	}
}
