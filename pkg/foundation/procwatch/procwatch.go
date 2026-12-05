// Package procwatch 运行耗时的外部命令(git clone、docker build、编译、ffmpeg 转码等),
// 让慢步骤"可见且有界",而不是静默地卡住。
//
// 解决的问题:exec.CommandContext 只能给命令一个总时限。总时限设短了,正常的大仓库克隆
// 会被误杀;设长了,一个卡在网络上的进程要等满几十分钟才被发现。而且失败时要么拿不到
// 输出,要么把几 MB 日志原样塞进错误。
//
// 核心机制:
//   - 卡死检测(Stall):连续一段时间没有任何输出就判定卡住并终止,与总时限互不替代;
//   - 停止原因可区分:卡死 / 自身超时 / 调用方 deadline 都包装为 *StoppedError,
//     调用方用 Stopped 判断后跳过重试——同样的命令重跑只会再等同样久;
//   - 只保留输出尾部若干行,逐行经 Redact 脱敏,\r 重绘的进度行只保留最新一行;
//   - 进程组终止(Unix):连同 shell 派生的子孙进程一起 SIGKILL,并设 WaitDelay
//     防止子进程持有管道导致 Wait 永不返回;
//   - 进度通过 context 上的 Observer 上报(节流),调用链中间层无需透传参数。
//
// 本包只提供机制:不读环境变量、不拼面向用户的文案,Event 与 StoppedError 都是结构化字段。
//
// 用法:
//
//	ctx = procwatch.WithObserver(ctx, func(ev procwatch.Event) { log.Info(ev.Stage, "kind", ev.Kind, "line", ev.Line) })
//	tail, err := procwatch.Run(ctx, func(ctx context.Context) *exec.Cmd {
//		return exec.CommandContext(ctx, "git", "clone", "--progress", url, dir)
//	}, procwatch.Options{Stage: "clone", Stall: 2 * time.Minute, Timeout: 30 * time.Minute, Redact: scrub})
//	if procwatch.Stopped(err) { /* 不要重试 */ }
package procwatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"time"
)

// Kind 是一次被监视命令的生命周期阶段。
type Kind string

const (
	Started   Kind = "started"
	Progress  Kind = "progress"
	Completed Kind = "completed"
	Failed    Kind = "failed"
)

// Event 是上报给 Observer 的一个生命周期事件。
type Event struct {
	Stage   string        // Options.Stage,稳定的步骤标识
	Kind    Kind          // 生命周期阶段
	Line    string        // Progress:最新一行输出(已脱敏)
	Tail    string        // Completed/Failed:输出尾部(已脱敏)
	Elapsed time.Duration // 自启动以来的耗时
	Err     error         // Failed:失败原因
}

// Observer 接收事件。它在读取输出的 goroutine 里被调用,不能长时间阻塞。
type Observer func(Event)

type observerKey struct{}

// WithObserver 把 observer 挂到 ctx 上,之后经此 ctx 发起的 Run 都会向它上报。
// 不挂 Observer 时 Run 仍提供卡死检测、超时与精简错误。
func WithObserver(ctx context.Context, observer Observer) context.Context {
	return context.WithValue(ctx, observerKey{}, observer)
}

func observerFrom(ctx context.Context) Observer {
	observer, _ := ctx.Value(observerKey{}).(Observer)
	return observer
}

// Options 描述一次被监视的命令。零值可用:不检测卡死、只受调用方 ctx 约束。
type Options struct {
	// Stage 是事件与错误里的稳定步骤标识,如 "clone"、"image"。
	Stage string
	// Stall 为连续无输出多久后判定卡死并终止;0 表示不检测。
	Stall time.Duration
	// Timeout 为整条命令的时限;0 表示只受调用方 ctx 约束。
	Timeout time.Duration
	// TailLines 为保留的输出尾部行数,默认 20。
	TailLines int
	// ProgressEvery 为 Progress 事件的最小间隔,默认 10s;负数关闭 Progress 事件。
	ProgressEvery time.Duration
	// WaitDelay 为进程退出或被终止后等待输出管道关闭的时间,默认 5s(仅 Run 生效)。
	WaitDelay time.Duration
	// Redact 在每行输出被保留或上报前脱敏(如抹掉 URL 中的 token)。
	Redact func(string) string
	// OnLine 收到每一个非空行(已脱敏),不受 Progress 节流影响;应尽快返回。
	OnLine func(string)
}

const (
	defaultTailLines     = 20
	defaultProgressEvery = 10 * time.Second
	defaultWaitDelay     = 5 * time.Second
)

// StopReason 是命令被本包或调用方时限终止的原因。
type StopReason string

const (
	ReasonStalled  StopReason = "stalled"  // 连续 Options.Stall 无输出
	ReasonTimeout  StopReason = "timeout"  // 超过 Options.Timeout
	ReasonDeadline StopReason = "deadline" // 调用方 ctx 的 deadline 到期
)

// StoppedError 表示命令因卡死或超时被终止。同样的命令再跑一次大概率等同样久,
// 调用方应据此跳过重试。
type StoppedError struct {
	Stage   string
	Reason  StopReason
	Limit   time.Duration // 触发的阈值(Stall 或 Timeout);ReasonDeadline 时为 0
	Elapsed time.Duration
	Err     error // 进程本身返回的错误(通常是 signal: killed)
}

func (e *StoppedError) Error() string {
	switch e.Reason {
	case ReasonStalled:
		return fmt.Sprintf("procwatch: %s stalled: no output for %s: %v", e.Stage, e.Limit, e.Err)
	case ReasonTimeout:
		return fmt.Sprintf("procwatch: %s timed out after %s: %v", e.Stage, e.Limit, e.Err)
	default:
		return fmt.Sprintf("procwatch: %s stopped by caller deadline after %s: %v", e.Stage, e.Elapsed.Round(time.Millisecond), e.Err)
	}
}

func (e *StoppedError) Unwrap() error { return e.Err }

// Stopped 报告 err 是否来自因卡死或超时而被终止的命令。
func Stopped(err error) bool {
	var stopped *StoppedError
	return errors.As(err, &stopped)
}

var (
	errStalled = errors.New("procwatch: no output")
	errTimeout = errors.New("procwatch: timeout")
)

// Run 启动 build 返回的命令并等待其结束。build 必须用传入的 ctx 调用
// exec.CommandContext;Run 接管 Stdout/Stderr、进程组与 Cancel。
// 返回值是脱敏后的输出尾部;失败时 err 说明原因(退出码、卡死、超时),不重复尾部内容。
func Run(ctx context.Context, build func(context.Context) *exec.Cmd, opts Options) (string, error) {
	waitDelay := opts.WaitDelay
	if waitDelay <= 0 {
		waitDelay = defaultWaitDelay
	}
	return RunWriter(ctx, func(ctx context.Context, out io.Writer) error {
		cmd := build(ctx)
		setProcessGroup(cmd)
		cmd.Stdout, cmd.Stderr = out, out
		cmd.WaitDelay = waitDelay
		return cmd.Run()
	}, opts)
}

// RunWriter 监视一个由调用方启动的执行过程:run 把输出写入 out,并在 ctx 取消时停止。
// 适合沙箱、远程执行等不直接持有 *exec.Cmd 的场景。若 run 并发写 out,
// OnLine 与 Observer 仍被串行调用。
func RunWriter(ctx context.Context, run func(context.Context, io.Writer) error, opts Options) (string, error) {
	observer := observerFrom(ctx)
	emit := func(ev Event) {
		if observer != nil {
			ev.Stage = opts.Stage
			observer(ev)
		}
	}
	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	if opts.Timeout > 0 {
		var stop context.CancelFunc
		runCtx, stop = context.WithTimeoutCause(runCtx, opts.Timeout, errTimeout)
		defer stop()
	}

	started := time.Now()
	every := opts.ProgressEvery
	if every == 0 {
		every = defaultProgressEvery
	}
	tailLines := opts.TailLines
	if tailLines <= 0 {
		tailLines = defaultTailLines
	}
	out := newLineWriter(tailLines, opts.Redact, started)
	var lastEmit time.Time
	out.onLine = func(line string, now time.Time) {
		if opts.OnLine != nil {
			opts.OnLine(line)
		}
		if every < 0 || now.Sub(lastEmit) < every {
			return
		}
		lastEmit = now
		emit(Event{Kind: Progress, Line: line, Elapsed: now.Sub(started)})
	}
	emit(Event{Kind: Started})

	done := make(chan struct{})
	if opts.Stall > 0 {
		go watchStall(runCtx, cancel, out, opts.Stall, done)
	}
	err := run(runCtx, out)
	close(done)
	out.flush()
	elapsed := time.Since(started)
	if errors.Is(err, exec.ErrWaitDelay) {
		// 进程已成功退出,只是子进程还持有管道;输出已读到的部分即可。
		err = nil
	}
	tail := out.tail()
	if err == nil {
		emit(Event{Kind: Completed, Tail: tail, Elapsed: elapsed})
		return tail, nil
	}
	err = classify(ctx, runCtx, opts, elapsed, err)
	emit(Event{Kind: Failed, Tail: tail, Elapsed: elapsed, Err: err})
	return tail, err
}

// classify 在命令因本包看门狗、自身超时或调用方 deadline 停止时把 err 包装成
// *StoppedError;调用方主动取消时保留取消原因;其余失败原样返回。
func classify(parent, runCtx context.Context, opts Options, elapsed time.Duration, err error) error {
	cause := context.Cause(runCtx)
	stopped := func(reason StopReason, limit time.Duration) error {
		return &StoppedError{Stage: opts.Stage, Reason: reason, Limit: limit, Elapsed: elapsed, Err: err}
	}
	switch {
	case errors.Is(cause, errStalled):
		return stopped(ReasonStalled, opts.Stall)
	case errors.Is(cause, errTimeout):
		return stopped(ReasonTimeout, opts.Timeout)
	case errors.Is(parent.Err(), context.DeadlineExceeded):
		return stopped(ReasonDeadline, 0)
	case parent.Err() != nil:
		return fmt.Errorf("procwatch: %s: %w: %w", opts.Stage, context.Cause(parent), err)
	}
	return err
}

func watchStall(ctx context.Context, cancel context.CancelCauseFunc, out *lineWriter, stall time.Duration, done <-chan struct{}) {
	tick := min(stall/4, time.Second)
	if tick <= 0 {
		tick = time.Millisecond
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if now.Sub(out.lastActivity()) >= stall {
				cancel(errStalled)
				return
			}
		}
	}
}
