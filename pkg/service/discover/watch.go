package discover

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"
)

var (
	watchRetryBase = 200 * time.Millisecond
	watchRetryMax  = 8 * time.Second
)

// WatchRetryPolicy 配置 WatchLoop 的指数退避。非正值使用默认值；
// ResetAfter 默认使用 Max，Initial 超过 Max 时从 Max 开始。
type WatchRetryPolicy struct {
	Initial    time.Duration
	Max        time.Duration
	ResetAfter time.Duration
}

// WatchOptions 控制实例快照的交付。零值会下发所有快照。
type WatchOptions struct {
	IgnoreEmptyUpdates  bool // 已有实例时过滤空快照，保留最近一次非空列表
	HasInitialInstances bool // 调用方已从首次 Find 等路径缓存了实例
}

// WatchLoop 持续订阅 serviceName 的实例变化，阻塞直到 ctx 取消才返回。
//
// Discovery.Watch 的契约是阻塞到 ctx 取消，但后端断连、registry 被 Close、
// 初始化失败等情况下会提前返回。WatchLoop 此时按指数退避重新订阅。
// 实现 WatchRetryPolicy() WatchRetryPolicy 的 Discovery 可以覆盖退避参数。
//
// 所有快照均会下发，空快照会让实例列表收敛到零。
func WatchLoop(ctx context.Context, d Discovery, serviceName string, n Notify) {
	WatchLoopWithOptions(ctx, d, serviceName, n, WatchOptions{})
}

// WatchLoopWithOptions 按指定的空快照策略持续订阅。
func WatchLoopWithOptions(ctx context.Context, d Discovery, serviceName string, n Notify, opts WatchOptions) {
	if opts.IgnoreEmptyUpdates {
		n = protectEmpty(serviceName, n, opts.HasInitialInstances)
	}
	var retry WatchRetryPolicy
	if provider, ok := d.(interface{ WatchRetryPolicy() WatchRetryPolicy }); ok {
		retry = provider.WatchRetryPolicy()
	}
	if retry.Initial <= 0 {
		retry.Initial = watchRetryBase
	}
	if retry.Max <= 0 {
		retry.Max = watchRetryMax
	}
	if retry.ResetAfter <= 0 {
		retry.ResetAfter = retry.Max
	}
	retry.Initial = min(retry.Initial, retry.Max)
	backoff := retry.Initial
	for ctx.Err() == nil {
		started := time.Now()
		err := d.Watch(ctx, serviceName, n)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > retry.ResetAfter {
			backoff = retry.Initial
		}
		slog.Warn("discovery watch exited unexpectedly, reconnecting",
			slog.String("service", serviceName),
			slog.Any("err", err),
			slog.Duration("backoff", backoff))
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff += min(backoff, retry.Max-backoff)
	}
}

func protectEmpty(serviceName string, n Notify, hasInitialInstances bool) Notify {
	var hadInstances atomic.Bool
	hadInstances.Store(hasInitialInstances)
	return func(services []ServiceInfo) {
		if len(services) == 0 && hadInstances.Load() {
			slog.Warn("discovery pushed empty instance list, keeping last known instances",
				slog.String("service", serviceName))
			return
		}
		if len(services) > 0 {
			hadInstances.Store(true)
		}
		n(services)
	}
}
