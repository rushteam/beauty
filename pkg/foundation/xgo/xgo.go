package xgo

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"math"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rushteam/beauty/pkg/service/logger"
)

// Pool 协程池接口，提供安全的协程执行能力
type Pool interface {
	// Go 提交一个任务到协程池执行
	Go(f func())
	// GoWithContext 提交带上下文的任务
	GoWithContext(ctx context.Context, f func(ctx context.Context))
	// NewWaitGroup 创建一个新的 WaitGroup，用于批量任务管理
	NewWaitGroup() *WaitGroup
	// NewErrorGroup 创建一个新的 ErrorGroup，用于错误收集和快速失败
	NewErrorGroup() *ErrorGroup
	// NewErrorGroupWithContext 创建带上下文的 ErrorGroup
	NewErrorGroupWithContext(ctx context.Context) (*ErrorGroup, context.Context)
	// Workers 返回当前活跃的 worker 数量
	Workers() int32
	// PendingTasks 返回待处理的任务数量
	PendingTasks() int
	// Close 优雅关闭协程池，等待所有任务完成
	Close() error
	// CloseWithTimeout 带超时的关闭协程池
	CloseWithTimeout(timeout time.Duration) error
}

// WaitGroup 协程池的等待组，提供批量任务管理能力
type WaitGroup struct {
	pool *wokerpool
	wg   sync.WaitGroup
}

// Go 提交任务到协程池并加入等待组
func (w *WaitGroup) Go(f func()) {
	w.wg.Add(1)
	if !w.pool.addTask(&Task{fn: func() {
		defer w.wg.Done()
		f()
	}}) {
		w.wg.Done()
	}
}

// GoWithContext 跳过已取消的任务，仍然结清等待计数。
func (w *WaitGroup) GoWithContext(ctx context.Context, f func(context.Context)) {
	w.Go(func() {
		if ctx.Err() == nil {
			f(ctx)
		}
	})
}

// Wait 等待所有任务完成
func (w *WaitGroup) Wait() {
	w.wg.Wait()
}

// Add 手动增加等待计数（高级用法）
func (w *WaitGroup) Add(delta int) {
	w.wg.Add(delta)
}

// Done 手动减少等待计数（高级用法）
func (w *WaitGroup) Done() {
	w.wg.Done()
}

// ErrorGroup 协程池的错误组，提供错误收集和快速失败能力
type ErrorGroup struct {
	pool   *wokerpool
	wg     sync.WaitGroup
	ctx    context.Context
	cancel context.CancelFunc

	errOnce sync.Once
	err     error
	errMu   sync.RWMutex
}

var (
	ErrPoolClosed  = errors.New("xgo: worker pool closed")
	ErrTaskAborted = errors.New("xgo: task aborted")
)

func (eg *ErrorGroup) report(err error) {
	if err == nil {
		return
	}
	eg.errOnce.Do(func() {
		eg.errMu.Lock()
		eg.err = err
		eg.errMu.Unlock()
		if eg.cancel != nil {
			eg.cancel()
		}
	})
}

// Go 提交任务到错误组。取消、拒绝、异常退出均会结束这一次等待。
func (eg *ErrorGroup) Go(f func() error) {
	eg.wg.Add(1)
	task := &Task{fn: func() {
		defer eg.wg.Done()
		if eg.ctx != nil && eg.ctx.Err() != nil {
			eg.report(eg.ctx.Err())
			return
		}
		// 让池的 panicHandler 继续处理异常，同时避免 Wait 报告成功。
		err := ErrTaskAborted
		defer func() { eg.report(err) }()
		err = f()
	}}
	if !eg.pool.addTask(task) {
		eg.report(ErrPoolClosed)
		eg.wg.Done()
	}
}

// GoWithContext 在开始执行时合并调用者和错误组的取消信号。
func (eg *ErrorGroup) GoWithContext(ctx context.Context, f func(context.Context) error) {
	eg.Go(func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if eg.ctx == nil {
			return f(ctx)
		}
		merged, cancel := context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(eg.ctx, cancel)
		defer stop()
		if err := eg.ctx.Err(); err != nil {
			return err
		}
		return f(merged)
	})
}

// Wait 等待所有任务完成并返回第一个错误
func (eg *ErrorGroup) Wait() error {
	eg.wg.Wait()

	eg.errMu.RLock()
	defer eg.errMu.RUnlock()
	return eg.err
}

// Context 返回 ErrorGroup 的上下文
func (eg *ErrorGroup) Context() context.Context {
	return eg.ctx
}

// Task 任务结构体
type Task struct {
	fn   func()
	ctx  context.Context
	name string // 任务名称，用于调试
}

type wokerpool struct {
	cap            int32
	scaleThreshold int
	workerNum      int32
	closed         bool // 与提交任务、启动 worker 共用 taskLock

	taskLock sync.RWMutex
	tasks    *list.List
	ready    *sync.Cond

	panicHandler func(taskName string, panicValue any, stack []byte)

	wg sync.WaitGroup // 等待所有 worker 完成
}

func WithSetCap(cap int32) Option {
	return func(p *wokerpool) {
		p.cap = cap
	}
}

// WithPanicHandler 设置 panic 处理函数
func WithPanicHandler(f func(taskName string, panicValue any, stack []byte)) Option {
	return func(p *wokerpool) {
		p.panicHandler = f
	}
}

// WithScaleThreshold 设置扩容阈值
func WithScaleThreshold(threshold int) Option {
	return func(p *wokerpool) {
		p.scaleThreshold = threshold
	}
}

type Option func(p *wokerpool)

func New(opts ...Option) Pool {
	p := &wokerpool{
		cap:            math.MaxInt32,
		scaleThreshold: 1,
		tasks:          new(list.List),
	}
	// 默认的 panic 处理函数
	p.ready = sync.NewCond(&p.taskLock)
	p.panicHandler = func(taskName string, panicValue any, stack []byte) {
		if taskName != "" {
			logger.Error("panic in worker pool task", "task", taskName, "panic", panicValue, "stack", string(stack))
		} else {
			logger.Error("panic in worker pool", "panic", panicValue, "stack", string(stack))
		}
	}
	for _, o := range opts {
		o(p)
	}
	return p
}

func (p *wokerpool) Go(f func()) {
	p.addTask(&Task{fn: f})
}

func (p *wokerpool) NewWaitGroup() *WaitGroup {
	return &WaitGroup{
		pool: p,
	}
}

func (p *wokerpool) NewErrorGroup() *ErrorGroup {
	return &ErrorGroup{
		pool: p,
	}
}

func (p *wokerpool) NewErrorGroupWithContext(ctx context.Context) (*ErrorGroup, context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	eg := &ErrorGroup{
		pool:   p,
		ctx:    ctx,
		cancel: cancel,
	}
	return eg, ctx
}

func (p *wokerpool) GoWithContext(ctx context.Context, f func(context.Context)) {
	p.addTask(&Task{fn: func() { f(ctx) }, ctx: ctx})
}

// 检查关闭、入队和扩容在同一把锁下完成，Close 之后不再向空 WaitGroup 添加 worker。
func (p *wokerpool) addTask(task *Task) bool {
	p.taskLock.Lock()
	if p.closed {
		p.taskLock.Unlock()
		logger.Error("cannot submit task to closed worker pool")
		return false
	}
	p.tasks.PushBack(task)
	n := p.Workers()
	if n == 0 || (n < p.cap && p.tasks.Len() >= p.scaleThreshold) {
		p.run()
	}
	p.ready.Signal()
	p.taskLock.Unlock()
	return true
}

func (p *wokerpool) taskNum() int {
	p.taskLock.RLock()
	defer p.taskLock.RUnlock()
	return p.tasks.Len()
}

func (p *wokerpool) PendingTasks() int {
	return p.taskNum()
}

func (p *wokerpool) popTask() *Task {
	p.taskLock.Lock()
	defer p.taskLock.Unlock()
	for !p.closed && p.tasks.Len() == 0 {
		p.ready.Wait()
	}
	el := p.tasks.Front()
	if el == nil {
		return nil
	}
	return p.tasks.Remove(el).(*Task)
}

// 调用 run 时须持有 taskLock。
func (p *wokerpool) run() {
	atomic.AddInt32(&p.workerNum, 1)
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		defer func() {
			p.taskLock.Lock()
			// 任务调用 runtime.Goexit 时，最后一个 worker 仍需把队列交给后继。
			// 在本 worker 的 Done 前添加后继，Close 不会提前返回。
			if atomic.AddInt32(&p.workerNum, -1) == 0 && p.tasks.Len() > 0 {
				p.run()
			}
			p.taskLock.Unlock()
		}()
		for {
			task := p.popTask()
			if task == nil {
				return
			}
			if task.ctx != nil && task.ctx.Err() != nil {
				continue
			}
			p.executeTask(task)
		}
	}()
}

func (p *wokerpool) executeTask(task *Task) {
	defer func() {
		if r := recover(); r != nil && p.panicHandler != nil {
			stack := debug.Stack()
			p.panicHandler(task.name, r, stack)
		}
	}()

	task.fn()
}

func (p *wokerpool) Workers() int32 {
	return atomic.LoadInt32(&p.workerNum)
}

// Close 优雅关闭协程池，等待所有任务完成
func (p *wokerpool) Close() error {
	return p.CloseWithTimeout(0) // 无超时限制
}

// CloseWithTimeout 带超时的关闭协程池
func (p *wokerpool) CloseWithTimeout(timeout time.Duration) error {
	// 设置关闭标志
	p.taskLock.Lock()
	if p.closed {
		p.taskLock.Unlock()
		return fmt.Errorf("worker pool already closed")
	}
	p.closed = true
	p.ready.Broadcast()
	p.taskLock.Unlock()

	if timeout > 0 {
		done := make(chan struct{})
		go func() {
			p.wg.Wait()
			close(done)
		}()

		timer := time.NewTimer(timeout)
		select {
		case <-done:
			timer.Stop()
			return nil
		case <-timer.C:
			return fmt.Errorf("worker pool close timeout after %v", timeout)
		}
	} else {
		// 无超时等待
		p.wg.Wait()
		return nil
	}
}

var (
	defaultPoolOnce sync.Once
	defaultPool     Pool
)

func getDefaultPool() Pool {
	defaultPoolOnce.Do(func() { defaultPool = New(WithSetCap(1000)) })
	return defaultPool
}

// SafeGo 使用默认协程池安全执行协程
func SafeGo(f func()) {
	getDefaultPool().Go(f)
}

// SafeGoWithContext 使用默认协程池安全执行带上下文的协程
func SafeGoWithContext(ctx context.Context, f func(ctx context.Context)) {
	getDefaultPool().GoWithContext(ctx, f)
}

// NewWaitGroup 使用默认协程池创建 WaitGroup
func NewWaitGroup() *WaitGroup {
	return getDefaultPool().NewWaitGroup()
}

// NewErrorGroup 使用默认协程池创建 ErrorGroup
func NewErrorGroup() *ErrorGroup {
	return getDefaultPool().NewErrorGroup()
}

// NewErrorGroupWithContext 使用默认协程池创建带上下文的 ErrorGroup
func NewErrorGroupWithContext(ctx context.Context) (*ErrorGroup, context.Context) {
	return getDefaultPool().NewErrorGroupWithContext(ctx)
}
