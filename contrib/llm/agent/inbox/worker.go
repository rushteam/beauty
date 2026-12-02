package inbox

import (
	"context"
	"slices"
	"time"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
)

const (
	defaultPoll       = time.Second
	defaultMaxBackoff = time.Minute
	defaultWakePrompt = "信箱里有待处理的消息,请查看并处理。"
)

// Worker 在接收方空闲时,为可投递的 steer/queued 消息唤起一轮运行。同一时刻只跑一轮。
// 一轮结束后若唤起它的消息仍全部原样处于 pending(运行失败或模型没处理),按指数退避,
// 避免对持续失败的消息空转;退避期间有新消息写入时提前重试。
//
// 满足 beauty.Service(Start/String),可直接交给 beauty.New 管理生命周期。
type Worker struct {
	Provider *Provider
	Agent    agent.Agent
	// Request 是每轮的基础请求(模型、System 等),会追加 WakePrompt。
	Request    llm.Request
	WakePrompt string
	// Poll 是 Store 不支持 Notifier 时的轮询间隔,也是首次退避时长,默认 1s。
	Poll time.Duration
	// MaxBackoff 是无进展时的最大退避,默认 1min。
	MaxBackoff time.Duration
	// OnOutcome 在每轮结束后调用,可用于日志/指标。
	OnOutcome func(ctx context.Context, out agent.RunOutcome)
}

func (w *Worker) String() string {
	return "inbox-worker(" + w.Provider.Box.Owner + ")"
}

// Start 阻塞运行直到 ctx 取消,返回 nil。
func (w *Worker) Start(ctx context.Context) error {
	poll := w.Poll
	if poll <= 0 {
		poll = defaultPoll
	}
	maxBackoff := w.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = defaultMaxBackoff
	}
	box := w.Provider.Box
	run := w.Provider.Middleware()(w.Agent.Run)
	notifier, _ := box.Store.(Notifier)
	subscribe := func() <-chan struct{} {
		if notifier == nil {
			return nil
		}
		return notifier.Changed(box.Owner)
	}

	var backoff time.Duration
	for {
		// 先订阅再读取,读取之后到等待之前的写入不会丢。
		changed := subscribe()
		wait := poll
		ready, err := box.Ready(ctx, 0, Steer, Queued)
		if err == nil && len(ready) > 0 {
			out := agent.CollectOutcome(run(ctx, w.request()))
			if w.OnOutcome != nil {
				w.OnOutcome(ctx, out)
			}
			if ctx.Err() != nil {
				return nil
			}
			if w.progressed(ctx, ready) {
				backoff = 0
				continue
			}
			backoff = min(max(backoff*2, poll), maxBackoff)
			wait = backoff
			// 本轮自身的写入(回执、完成)不应提前结束退避,所以在运行之后重新订阅。
			changed = subscribe()
		}

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-changed:
		case <-timer.C:
		}
		timer.Stop()
	}
}

func (w *Worker) request() llm.Request {
	req := w.Request
	prompt := w.WakePrompt
	if prompt == "" {
		prompt = defaultWakePrompt
	}
	req.Messages = append(slices.Clip(req.Messages), llm.Message{Role: llm.User, Content: prompt, Source: llm.SourceMiddleware})
	return req
}

// progressed 判断唤起本轮的消息里是否至少有一条不再以同一修订处于可投递状态。
func (w *Worker) progressed(ctx context.Context, before []Message) bool {
	after, err := w.Provider.Box.Ready(ctx, 0, Steer, Queued)
	if err != nil {
		return false
	}
	still := make(map[string]uint64, len(after))
	for _, m := range after {
		still[m.ID] = m.Revision
	}
	for _, m := range before {
		if rev, ok := still[m.ID]; !ok || rev != m.Revision {
			return true
		}
	}
	return false
}
