package beauty

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rushteam/beauty/pkg/foundation/signals"
	"github.com/rushteam/beauty/pkg/foundation/xgo"
	"github.com/rushteam/beauty/pkg/service/core"
	"github.com/rushteam/beauty/pkg/service/discover"
	"github.com/rushteam/beauty/pkg/service/logger"
)

var (
	gpoolOnce sync.Once
	gpool     xgo.Pool
)

func getPool() xgo.Pool {
	gpoolOnce.Do(func() { gpool = xgo.New() })
	return gpool
}

type HookEvent int

const (
	//EventBeforeRun ..
	EventBeforeRun HookEvent = iota
	//EventAfterRun ..
	EventAfterRun
)

// HookFunc ..
type HookFunc func(app *App)

// Option ..
type Option func(app *App)

// WithService ..
func WithService(s Service) Option {
	return func(app *App) {
		app.services = append(app.services, s)
	}
}

func WithRegistry(r discover.Registry) Option {
	return func(app *App) {
		if r != nil {
			app.registry = append(app.registry, r)
		}
	}
}

// WithServiceErrorPropagation 让 Start 在所有服务退出、钩子执行完后返回首个
// 服务或注册错误。默认仅记录错误。正常关停引起的上下文取消不计入错误。
func WithServiceErrorPropagation(enabled bool) Option {
	return func(app *App) { app.propagateErrors = enabled }
}

// WithShutdownDrainDelay 设置优雅退出时"先注销、再停服"之间的排空等待。
// 关闭时框架会先从注册中心注销实例，等待该时长让客户端/负载均衡感知到下线，
// 再开始停止服务端，从而避免关闭瞬间仍有新请求被路由到本实例（滚动发布零停机）。
// 默认 0：仍保证"先注销后停服"的顺序，只是不额外等待。
// 仅对实现了 discover.Service 并配置了 registry 的服务生效。
func WithShutdownDrainDelay(d time.Duration) Option {
	return func(app *App) {
		app.drainDelay = d
	}
}

func WithComponent(c core.Component) Option {
	return func(app *App) {
		cancel := c.Init()
		logger.Info(fmt.Sprintf("component %s inited", c.Name()))
		app.Hook(EventAfterRun, func(app *App) {
			if cancel != nil {
				defer cancel()
			}
			logger.Info(fmt.Sprintf("component %s stopping...", c.Name()))
		})
	}
}

// Service ..
type Service interface {
	Start(ctx context.Context) error
	String() string
}

// ReadyNotifier is an optional interface a Service can implement to signal
// that it is ready to accept traffic (e.g. port is listening).
// startService waits for this signal before registering with the registry.
type ReadyNotifier interface {
	Ready() <-chan struct{}
}
type ServiceKind interface {
	Kind() string
}

// App ..
type App struct {
	run             atomic.Pointer[appRun]
	propagateErrors bool
	hooksMu         sync.Mutex
	hooks           map[HookEvent][]HookFunc
	services        []Service
	registry        []discover.Registry
	drainDelay      time.Duration
}

// Hook add a hook func to stage
func (app *App) Hook(stage HookEvent, fn HookFunc) {
	app.hooksMu.Lock()
	defer app.hooksMu.Unlock()
	app.hooks[stage] = append(app.hooks[stage], fn)
}

func (app *App) runHooks(stage HookEvent) {
	app.hooksMu.Lock()
	hooks := app.hooks[stage]
	app.hooksMu.Unlock()
	for _, h := range hooks {
		h(app)
	}
}

// New ..
func New(opts ...Option) *App {
	s := &App{
		hooks: make(map[HookEvent][]HookFunc),
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// appRun 只属于本次 Start。服务退出期间仍持有运行权，避免并发重复启动。
type appRun struct {
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	pending atomic.Int64
	errOnce sync.Once
	err     error
}

// 仅忽略由正常关停产生的取消。Join 中独立的清理错误仍需上报。
func onlyCancellation(err, cause error) bool {
	if cause == nil {
		return false
	}
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		children := e.Unwrap()
		for _, child := range children {
			if !onlyCancellation(child, cause) {
				return false
			}
		}
		return len(children) > 0
	case interface{ Unwrap() error }:
		return onlyCancellation(e.Unwrap(), cause)
	default:
		return errors.Is(err, cause)
	}
}

func (r *appRun) reportError(ctx context.Context, message string, err error) {
	if onlyCancellation(err, ctx.Err()) {
		return
	}
	r.errOnce.Do(func() { r.err = err })
	logger.Error(message, "error", err)
}

// Start 启动所有服务。任一服务返回或 ctx 取消时，等待所有服务退出。
func (s *App) Start(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	run := &appRun{ctx: ctx, cancel: cancel}
	run.pending.Store(int64(len(s.services)))
	// 在发布 Ready 前决定是否启动。调用前已取消只清理组件；发布后取消仍走完整停机流程。
	start := ctx.Err() == nil
	if !s.run.CompareAndSwap(nil, run) {
		return nil
	}
	defer s.run.Store(nil)
	if start {
		signals.NotifyShutdownContext(ctx, cancel)
		s.runHooks(EventBeforeRun)
		for _, srv := range s.services {
			s.startService(run, srv)
		}
	}
	<-ctx.Done()
	run.wg.Wait()
	s.runHooks(EventAfterRun)
	defer logger.Sync()
	if s.propagateErrors {
		return run.err
	}
	return nil
}

func (s *App) startService(run *appRun, srv Service) {
	ctx := run.ctx
	// serveCtx 单独控制 server 何时停止，由下面的编排 goroutine 在"注销 + 排空"之后才取消，
	// 而不是与注销同时发生——这样关闭顺序为：先注销 → 等客户端感知 → 再停 server。
	// 用 WithoutCancel 保留父 ctx 的 value（logger/trace 等），但不跟随父 ctx 取消，
	// 由 stopServe 决定停止时机；父 ctx 取消会经编排 goroutine 转化为 stopServe。
	serveCtx, stopServe := context.WithCancel(context.WithoutCancel(ctx))

	// 编排 goroutine：就绪后注册；shutdown 时按 注销 → 排空 → 停服 的顺序收尾。
	run.wg.Add(1)
	go func(srv Service) {
		defer run.wg.Done()
		defer stopServe() // 兜底：本 goroutine 任意路径退出都确保 server 被通知停止

		// 等待就绪；就绪前若已开始关停则直接退出
		if n, ok := srv.(ReadyNotifier); ok {
			select {
			case <-n.Ready():
			case <-ctx.Done():
				return
			case <-serveCtx.Done():
				return
			}
		}

		if ctx.Err() != nil || serveCtx.Err() != nil {
			return
		}

		// 所有退出路径共享注销与排空，包含仅部分注册中心成功的情况。
		var stops []context.CancelFunc
		defer func() {
			if len(stops) == 0 {
				return
			}
			for _, stop := range stops {
				stop()
			}
			if s.drainDelay > 0 && serveCtx.Err() == nil {
				select {
				case <-time.After(s.drainDelay):
				case <-serveCtx.Done():
				}
			}
		}()
		if v, ok := srv.(discover.Service); ok {
			for _, r := range s.registry {
				if ctx.Err() != nil || serveCtx.Err() != nil {
					return
				}
				stop, err := discover.RegisterService(ctx, r, v)
				if err != nil {
					run.reportError(ctx, "service registry.Register error", err)
					// 其他服务也需要收到停机信号，不能等本服务清理完成才取消。
					run.cancel()
					return
				}
				if stop != nil {
					stops = append(stops, stop)
				}
			}
		}
		run.pending.Add(-1)
		select {
		case <-ctx.Done():
		case <-serveCtx.Done():
		}
	}(srv)

	// serve goroutine：运行服务；退出时调用 run.cancel 让整个 app 进入 shutdown。
	run.wg.Add(1)
	go func(srv Service) {
		defer run.wg.Done()
		defer run.cancel()
		defer stopServe()
		if err := srv.Start(serveCtx); err != nil {
			run.reportError(serveCtx, "service start error", err)
		}
	}(srv)
}

// Ready 表示应用已进入 Start 且尚未开始关停。服务可能仍在启动。
func (s *App) Ready() bool {
	run := s.run.Load()
	return run != nil && run.ctx.Err() == nil
}

// ServicesReady 在所有服务完成启动编排后返回 true，关停时返回 false。
// 实现 ReadyNotifier 的服务须发出就绪信号。其他服务不等待监听。
// 注册只等待注册函数返回，不等待后台注册成功或业务依赖健康。
func (s *App) ServicesReady() bool {
	run := s.run.Load()
	return run != nil && run.pending.Load() == 0 && run.ctx.Err() == nil
}

func Go(f func()) {
	getPool().Go(f)
}
