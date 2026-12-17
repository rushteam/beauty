package nacos

import (
	"context"
	"errors"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nacos-group/nacos-sdk-go/v2/clients/naming_client"
	"github.com/nacos-group/nacos-sdk-go/v2/model"
	"github.com/nacos-group/nacos-sdk-go/v2/vo"
	"github.com/rushteam/beauty/pkg/infra/nacos"
	"github.com/rushteam/beauty/pkg/service/discover"
	"github.com/rushteam/beauty/pkg/service/discover/internal/clientpool"
)

type fakeNaming struct {
	naming_client.INamingClient
	subs, unsubs      atomic.Int32
	closed            atomic.Int32
	disconnected      atomic.Bool
	subscribeRejected atomic.Bool
	empty             atomic.Bool
}

func (f *fakeNaming) SelectInstances(vo.SelectInstancesParam) ([]model.Instance, error) {
	if f.disconnected.Load() {
		return nil, errors.New("client not connected, current status:UNHEALTHY")
	}
	if f.empty.Load() {
		return nil, errors.New("instance list is empty!")
	}
	return nil, nil
}

func TestEmptyInstanceListIsValidSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		created := useFakeNaming(t)
		reg := NewRegistry(&Config{})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		if _, err := reg.Find(ctx, "svc"); err != nil {
			t.Fatal(err)
		}
		created()[0].empty.Store(true)
		if got, err := reg.Find(ctx, "svc"); len(got) != 0 || err != nil {
			t.Fatalf("Find returned %v, %v for an empty service", got, err)
		}
		updates := make(chan []discover.ServiceInfo, 1)
		go func() { _ = reg.Watch(ctx, "svc", func(services []discover.ServiceInfo) { updates <- services }) }()
		synctest.Wait()
		select {
		case got := <-updates:
			if len(got) != 0 {
				t.Fatalf("Watch published %v for an empty service", got)
			}
		default:
			t.Fatal("Watch did not publish the empty initial snapshot")
		}
	})
}
func (f *fakeNaming) Subscribe(*vo.SubscribeParam) error {
	f.subs.Add(1)
	if f.subscribeRejected.Load() {
		return errors.New("client not connected, current status:UNHEALTHY")
	}
	return nil
}
func (f *fakeNaming) Unsubscribe(*vo.SubscribeParam) error { f.unsubs.Add(1); return nil }
func (f *fakeNaming) CloseClient()                         { f.closed.Add(1) }

// useFakeNaming 替换客户端构造与共享池，返回已创建的 fake 列表。
func useFakeNaming(t *testing.T) func() []*fakeNaming {
	t.Helper()
	var mu sync.Mutex
	var created []*fakeNaming
	oldNew, oldPool := newNamingClient, discoveryClients
	newNamingClient = func(*nacos.Config) (naming_client.INamingClient, error) {
		f := &fakeNaming{}
		mu.Lock()
		created = append(created, f)
		mu.Unlock()
		return f, nil
	}
	discoveryClients = clientpool.New(clientpool.DefaultIdleTimeout, func(c *discoveryClient) { c.CloseClient() })
	t.Cleanup(func() { newNamingClient, discoveryClients = oldNew, oldPool })
	return func() []*fakeNaming {
		mu.Lock()
		defer mu.Unlock()
		return append([]*fakeNaming(nil), created...)
	}
}

// 模拟 resolver 每次 Build 都 NewFromURL：同一配置只应创建一个 client，
// 所有 Watch 结束且闲置超时后 client 必须被关闭。
func TestWatch_SharesAndReleasesDiscoveryClient(t *testing.T) {
	created := useFakeNaming(t)
	u, _ := url.Parse("nacos://127.0.0.1:8848/svc?namespace=dev&discovery_idle_timeout=30ms")

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for range 5 {
		reg, err := NewFromURL(*u)
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = reg.Watch(ctx, "svc", func([]discover.ServiceInfo) {})
		}()
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		if cs := created(); len(cs) == 1 && cs[0].subs.Load() == 5 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("want 1 shared client with 5 subscriptions, got %d clients", len(created()))
		}
		time.Sleep(5 * time.Millisecond)
	}
	f := created()[0]

	cancel()
	wg.Wait()
	if got := f.unsubs.Load(); got != 5 {
		t.Fatalf("unsubscribes = %d, want 5", got)
	}
	deadline = time.Now().Add(time.Second)
	for f.closed.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("client not closed after all watches ended")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := f.closed.Load(); got != 1 {
		t.Fatalf("CloseClient called %d times, want 1", got)
	}
}

func TestFind_ReleasesDiscoveryClient(t *testing.T) {
	created := useFakeNaming(t)
	reg := NewRegistry(&Config{Addr: []string{"127.0.0.1:8848"}, DiscoveryIdleTimeout: 10 * time.Millisecond})
	// hold 保持一个引用，避免循环间隙触发闲置关闭
	hold, err := reg.acquireDiscoveryClient()
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := reg.Find(context.Background(), "svc"); err != nil {
			t.Fatal(err)
		}
	}
	hold.Release()
	if n := len(created()); n != 1 {
		t.Fatalf("repeated Find created %d clients, want 1", n)
	}
	deadline := time.Now().Add(time.Second)
	for created()[0].closed.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("client not closed after Find finished")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestWatchLoop_ReplacesSharedClientAfterSustainedDisconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		created := useFakeNaming(t)
		reg := NewRegistry(&Config{Addr: []string{"127.0.0.1:8848"}})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		notify := func([]discover.ServiceInfo) {}

		go discover.WatchLoop(ctx, reg, "already_watching", notify)
		synctest.Wait()
		old := created()[0]
		old.disconnected.Store(true)
		if _, err := reg.Find(ctx, "new_service"); err == nil {
			t.Fatal("Find succeeded with a disconnected SDK client")
		}
		if old.closed.Load() != 0 {
			t.Fatal("the first connection error must leave time for SDK recovery")
		}

		go discover.WatchLoop(ctx, reg, "new_service", notify)
		// 触发失效的 Watch 仍需等自己当前的退避结束。
		time.Sleep(4 * discoveryReconnectGrace)
		synctest.Wait()
		clients := created()
		if len(clients) != 2 || old.closed.Load() != 1 {
			t.Fatalf("created %d clients and closed the old client %d times, want 2 and 1", len(clients), old.closed.Load())
		}
		if got := clients[1].subs.Load(); got != 2 {
			t.Fatalf("new client subscriptions = %d, want both watches to resubscribe", got)
		}
	})
}

func TestDiscoveryIdleTimeout_DefaultAndOverride(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		created := useFakeNaming(t)
		reg := NewRegistry(&Config{})
		explicitDefault := NewRegistry(&Config{DiscoveryIdleTimeout: clientpool.DefaultIdleTimeout})
		short := NewRegistry(&Config{DiscoveryIdleTimeout: time.Second})
		for _, r := range []*Registry{reg, explicitDefault, short} {
			if _, err := r.Find(context.Background(), "svc"); err != nil {
				t.Fatal(err)
			}
		}
		clients := created()
		if len(clients) != 2 {
			t.Fatalf("created %d clients, want default configs to share and the override to use its own client", len(clients))
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if clients[0].closed.Load() != 0 || clients[1].closed.Load() != 1 {
			t.Fatal("only the client with a short idle timeout should be closed")
		}
		time.Sleep(clientpool.DefaultIdleTimeout)
		synctest.Wait()
		if clients[0].closed.Load() != 1 {
			t.Fatal("default client should be closed after 90 seconds of idle time")
		}
	})
}

func TestWatch_ReusesClientAfterTransientSubscribeError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		created := useFakeNaming(t)
		reg := NewRegistry(&Config{})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if _, err := reg.Find(ctx, "svc"); err != nil {
			t.Fatal(err)
		}
		client := created()[0]
		client.subscribeRejected.Store(true)
		if err := reg.Watch(ctx, "svc", func([]discover.ServiceInfo) {}); err == nil {
			t.Fatal("Watch accepted a failed subscription")
		}
		if got := client.unsubs.Load(); got != 1 {
			t.Fatalf("failed Subscribe cleanup called Unsubscribe %d times, want 1", got)
		}
		client.subscribeRejected.Store(false)
		go discover.WatchLoop(ctx, reg, "svc", func([]discover.ServiceInfo) {})
		synctest.Wait()
		if len(created()) != 1 || client.subs.Load() != 2 || client.closed.Load() != 0 {
			t.Fatal("a transient failure should allow a successful retry on the same client")
		}
	})
}

func TestDiscoveryRecoveryConfiguration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		created := useFakeNaming(t)
		u, err := url.Parse("nacos://127.0.0.1:8848/svc?request_timeout=2s&discovery_reconnect_grace=1s&discovery_error_max_gap=600ms&watch_retry_initial=100ms&watch_retry_max=400ms&watch_retry_reset_after=1s")
		if err != nil {
			t.Fatal(err)
		}
		reg, err := NewFromURL(*u)
		if err != nil {
			t.Fatal(err)
		}
		wantRetry := discover.WatchRetryPolicy{Initial: 100 * time.Millisecond, Max: 400 * time.Millisecond, ResetAfter: time.Second}
		if got := reg.WatchRetryPolicy(); got != wantRetry {
			t.Fatalf("Watch retry policy = %+v, want %+v", got, wantRetry)
		}
		factory := newNamingClient
		newNamingClient = func(c *nacos.Config) (naming_client.INamingClient, error) {
			if c.RequestTimeout != 2*time.Second {
				t.Fatalf("SDK request timeout = %v, want 2s", c.RequestTimeout)
			}
			return factory(c)
		}

		ctx := context.Background()
		if _, err := reg.Find(ctx, "svc"); err != nil {
			t.Fatal(err)
		}
		old := created()[0]
		old.disconnected.Store(true)
		failFind := func() {
			t.Helper()
			if _, err := reg.Find(ctx, "svc"); err == nil {
				t.Fatal("Find should report the disconnect")
			}
		}
		failFind()
		time.Sleep(2 * time.Second)
		failFind()
		if old.closed.Load() != 0 {
			t.Fatal("an error after the configured gap must start a new failure window")
		}
		time.Sleep(500 * time.Millisecond)
		failFind()
		time.Sleep(500 * time.Millisecond)
		failFind()
		if old.closed.Load() != 1 {
			t.Fatal("client must be closed after the configured grace period")
		}
		if _, err := reg.Find(ctx, "svc"); err != nil {
			t.Fatalf("Find with the replacement client: %v", err)
		}
	})
}
