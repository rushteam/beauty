package inbox

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/rushteam/beauty/contrib/llm/agent"
)

// Summary 是消息的元数据加有界摘录,不含全文。
type Summary struct {
	ID        string    `json:"id"`
	Revision  uint64    `json:"revision"`
	From      string    `json:"from"`
	Subject   string    `json:"subject,omitempty"`
	Delivery  Delivery  `json:"delivery"`
	Status    Status    `json:"status"`
	Size      int       `json:"size"`
	CreatedAt time.Time `json:"created_at"`
	NotBefore time.Time `json:"not_before,omitzero"`
	Excerpt   string    `json:"excerpt,omitempty"`
}

func summarize(m Message, excerpt int) Summary {
	return Summary{
		ID:        m.ID,
		Revision:  m.Revision,
		From:      m.From,
		Subject:   m.Subject,
		Delivery:  m.Delivery,
		Status:    m.Status,
		Size:      len(m.Body),
		CreatedAt: m.CreatedAt,
		NotBefore: m.NotBefore,
		Excerpt:   excerptOf(m.Body, excerpt),
	}
}

// excerptOf 取前 n 字节(按 UTF-8 边界),换行折叠为空格。
func excerptOf(s string, n int) string {
	if n <= 0 {
		return ""
	}
	cut := false
	if len(s) > n {
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
		s, cut = s[:n], true
	}
	b := []byte(s)
	for i, c := range b {
		if c == '\n' || c == '\r' || c == '\t' {
			b[i] = ' '
		}
	}
	if cut {
		return string(b) + "…"
	}
	return string(b)
}

// Tools 返回 message_send/list/read/complete/defer 五个工具。
func (b *Box) Tools() []agent.Tool {
	return []agent.Tool{
		agent.Func("message_send",
			"给另一个 agent 发消息。delivery: steer(对方运行中也尽快看到)、queued(默认,对方空闲时单独处理)、next_turn(对方下次运行时再看)。key 非空时替换你之前发给对方、尚未送达的同 key 消息。",
			json.RawMessage(`{"type":"object","properties":{"to":{"type":"string"},"subject":{"type":"string"},"body":{"type":"string"},"delivery":{"type":"string","enum":["steer","queued","next_turn"]},"key":{"type":"string"}},"required":["to","body"]}`),
			func(ctx context.Context, args json.RawMessage) (string, error) {
				var in struct {
					To, Subject, Body, Delivery, Key string
				}
				if err := decode(args, &in); err != nil {
					return "", err
				}
				m, err := b.Send(ctx, Outgoing{To: in.To, Subject: in.Subject, Body: in.Body, Delivery: Delivery(in.Delivery), Key: in.Key})
				if err != nil {
					return "", err
				}
				return marshal(map[string]any{"id": m.ID, "revision": m.Revision, "to": m.To, "delivery": m.Delivery})
			}),
		agent.Func("message_list",
			"列出发给你的消息摘要(不含全文)。status 默认 pending 与 delivered,也可传 done。",
			json.RawMessage(`{"type":"object","properties":{"status":{"type":"string","enum":["pending","delivered","done"]},"from":{"type":"string"},"limit":{"type":"integer","minimum":1,"maximum":100}}}`),
			func(ctx context.Context, args json.RawMessage) (string, error) {
				var in struct {
					Status, From string
					Limit        int
				}
				if err := decode(args, &in); err != nil {
					return "", err
				}
				msgs, err := b.List(ctx, ListOptions{Status: Status(in.Status), From: in.From, Limit: in.Limit})
				if err != nil {
					return "", err
				}
				out := make([]Summary, len(msgs))
				for i, m := range msgs {
					out[i] = summarize(m, defaultExcerpt)
				}
				return marshal(out)
			}),
		agent.Func("message_read",
			"读取一条消息的全文。",
			json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}`),
			func(ctx context.Context, args json.RawMessage) (string, error) {
				var in struct{ ID string }
				if err := decode(args, &in); err != nil {
					return "", err
				}
				m, err := b.Read(ctx, in.ID)
				if err != nil {
					return "", err
				}
				return marshal(struct {
					Summary
					Body string `json:"body"`
				}{Summary: summarize(m, 0), Body: m.Body})
			}),
		agent.Func("message_complete",
			"把处理完的消息标记为完成。refs 中每项须带当前 revision;任一项已被修订时整批失败,需重新读取。",
			json.RawMessage(`{"type":"object","properties":{"refs":{"type":"array","items":{"type":"object","properties":{"id":{"type":"string"},"revision":{"type":"integer"}},"required":["id","revision"]}}},"required":["refs"]}`),
			func(ctx context.Context, args json.RawMessage) (string, error) {
				var in struct{ Refs []Ref }
				if err := decode(args, &in); err != nil {
					return "", err
				}
				if err := b.Complete(ctx, in.Refs...); err != nil {
					return "", err
				}
				return marshal(map[string]any{"completed": len(in.Refs)})
			}),
		agent.Func("message_defer",
			"暂不处理某条消息,seconds 秒后重新投递。会产生新 revision。",
			json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"},"revision":{"type":"integer"},"seconds":{"type":"integer","minimum":1}},"required":["id","revision","seconds"]}`),
			func(ctx context.Context, args json.RawMessage) (string, error) {
				var in struct {
					ID       string
					Revision uint64
					Seconds  int64
				}
				if err := decode(args, &in); err != nil {
					return "", err
				}
				m, err := b.Defer(ctx, Ref{ID: in.ID, Revision: in.Revision}, time.Duration(in.Seconds)*time.Second)
				if err != nil {
					return "", err
				}
				return marshal(map[string]any{"id": m.ID, "revision": m.Revision, "not_before": m.NotBefore})
			}),
	}
}

func decode(args json.RawMessage, v any) error {
	if len(args) == 0 || string(args) == "null" {
		return nil
	}
	if err := json.Unmarshal(args, v); err != nil {
		return fmt.Errorf("inbox: unmarshal args: %w", err)
	}
	return nil
}

func marshal(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("inbox: marshal result: %w", err)
	}
	return string(b), nil
}
