package inbox

import (
	"context"
	"fmt"
	"iter"
	"slices"
	"strings"
	"sync"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
)

const (
	defaultExcerpt   = 200
	defaultMaxDigest = 20
)

// Provider 把信箱接入 Runner:
//   - Middleware:每轮开始时把可投递消息的摘要追加到请求尾部,并注入 message_* 工具;
//     这一轮以 Done 结束时,把本轮展示过的消息标为 delivered。暂停、出错的轮次不记回执,
//     消息会在之后的轮次再次出现(at-least-once)。Continue 恢复的运行不经过 Middleware。
//   - BeforeModel:运行中有新的 steer 消息时,在下一次模型调用前追加其摘要。
//
// 用法:Runner.Middlewares 加 p.Middleware(),Hooks.BeforeModel 调 p.BeforeModel。
type Provider struct {
	Box *Box
	// ExcerptBytes 是摘要中每条消息的正文摘录长度,默认 200。
	ExcerptBytes int
	// MaxDigest 是一次摘要最多列出的消息数,默认 20。
	MaxDigest int
	// NoTools 为 true 时不自动注入工具(已自行把 Box.Tools() 放进 Runner.Tools)。
	NoTools bool
}

type turnKey struct{ p *Provider }

type turnState struct {
	mu    sync.Mutex
	shown map[string]uint64
}

func (s *turnState) add(msgs []Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range msgs {
		s.shown[m.ID] = m.Revision
	}
}

func (s *turnState) unseen(msgs []Message) []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.DeleteFunc(msgs, func(m Message) bool {
		rev, ok := s.shown[m.ID]
		return ok && rev == m.Revision
	})
}

func (s *turnState) refs() []Ref {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Ref, 0, len(s.shown))
	for id, rev := range s.shown {
		out = append(out, Ref{ID: id, Revision: rev})
	}
	return out
}

func (p *Provider) excerpt() int {
	if p.ExcerptBytes > 0 {
		return p.ExcerptBytes
	}
	return defaultExcerpt
}

func (p *Provider) maxDigest() int {
	if p.MaxDigest > 0 {
		return p.MaxDigest
	}
	return defaultMaxDigest
}

// Middleware 返回 agent 中间件。同一 ctx 链上已经被同一 Provider 包过时直接透传,
// 因此 Worker 与 Runner.Middlewares 同时配置也不会重复注入。
func (p *Provider) Middleware() agent.AgentMiddleware {
	return func(next agent.AgentRunFunc) agent.AgentRunFunc {
		return func(ctx context.Context, req llm.Request, opts ...agent.Option) iter.Seq2[agent.Event, error] {
			if _, ok := ctx.Value(turnKey{p}).(*turnState); ok {
				return next(ctx, req, opts...)
			}
			return func(yield func(agent.Event, error) bool) {
				st := &turnState{shown: map[string]uint64{}}
				ctx := context.WithValue(ctx, turnKey{p}, st)

				ready, err := p.Box.Ready(ctx, p.maxDigest()+1)
				if err != nil {
					yield(agent.Event{}, fmt.Errorf("inbox: load digest: %w", err))
					return
				}
				if len(ready) > 0 {
					shown := ready[:min(len(ready), p.maxDigest())]
					st.add(shown)
					req.Messages = append(slices.Clip(req.Messages), llm.Message{
						Role:    llm.User,
						Content: p.digest(shown, len(ready) > len(shown)),
						Source:  llm.SourceContext,
					})
				}
				if !p.NoTools {
					opts = append(slices.Clip(opts), agent.WithTools(p.Box.Tools()))
				}

				for ev, err := range next(ctx, req, opts...) {
					if err == nil && ev.Type == agent.EventFinal {
						// 必须先于 yield:调用方拿到终态后可能直接停止迭代。
						_ = p.Box.MarkDelivered(ctx, st.refs()...)
					}
					if !yield(ev, err) || err != nil {
						return
					}
				}
			}
		}
	}
}

// BeforeModel 在运行中追加新到的 steer 消息摘要;不在 Middleware 包裹的运行中时什么都不做。
func (p *Provider) BeforeModel(ctx context.Context, _ int, req *llm.Request) error {
	st, ok := ctx.Value(turnKey{p}).(*turnState)
	if !ok {
		return nil
	}
	ready, err := p.Box.Ready(ctx, p.maxDigest(), Steer)
	if err != nil {
		return nil
	}
	ready = st.unseen(ready)
	if len(ready) == 0 {
		return nil
	}
	st.add(ready)
	req.Messages = append(req.Messages, llm.Message{
		Role:    llm.User,
		Content: p.digest(ready, false),
		Source:  llm.SourceContext,
	})
	return nil
}

func (p *Provider) digest(msgs []Message, more bool) string {
	slices.SortStableFunc(msgs, func(a, b Message) int {
		return deliveryRank(a.Delivery) - deliveryRank(b.Delivery)
	})
	var sb strings.Builder
	fmt.Fprintf(&sb, "<inbox>\n你有 %d 条新消息(以下仅为摘要)。用 message_read 读全文;处理完用 message_complete 标记完成;暂不处理用 message_defer。\n", len(msgs))
	for _, m := range msgs {
		fmt.Fprintf(&sb, "- id=%s revision=%d from=%q delivery=%s size=%d", m.ID, m.Revision, m.From, m.Delivery, len(m.Body))
		if m.Subject != "" {
			fmt.Fprintf(&sb, " subject=%q", excerptOf(m.Subject, p.excerpt()))
		}
		if ex := excerptOf(m.Body, p.excerpt()); ex != "" {
			fmt.Fprintf(&sb, " excerpt=%q", ex)
		}
		sb.WriteByte('\n')
	}
	if more {
		sb.WriteString("还有更多消息未列出,用 message_list 查看。\n")
	}
	sb.WriteString("</inbox>")
	return sb.String()
}

func deliveryRank(d Delivery) int {
	switch d {
	case Steer:
		return 0
	case Queued:
		return 1
	default:
		return 2
	}
}
