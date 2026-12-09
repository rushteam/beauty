package mcpagent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/mcp"
)

// AgentInput 是 ServeAgent 注册的工具入参。
type AgentInput struct {
	Input string `json:"input" jsonschema:"交给 agent 的任务或问题"`
}

// ServeOption 配置 ServeAgent。
type ServeOption func(*serveConfig)

type serveConfig struct {
	name       string
	desc       string
	request    func(ctx context.Context, input string) llm.Request
	resolve    func(ctx context.Context, reqs []agent.Requirement) []agent.Resolution
	maxResumes int
}

// WithToolName 指定工具名(默认 agent.Info().Name,为空时 "agent")。
func WithToolName(name string) ServeOption {
	return func(c *serveConfig) { c.name = name }
}

// WithToolDescription 指定工具描述(默认 agent.Info().Description)。
func WithToolDescription(desc string) ServeOption {
	return func(c *serveConfig) { c.desc = desc }
}

// WithRequest 自定义由工具入参构造的请求(模型、system 等);默认只含一条用户消息。
func WithRequest(fn func(ctx context.Context, input string) llm.Request) ServeOption {
	return func(c *serveConfig) { c.request = fn }
}

// WithAutoResolve 让 agent 暂停(如工具需要审批)时由 fn 给出决议并继续,最多 maxResumes 次(<=0 用 8)。
// fn 返回空切片表示无法决议,本次调用以错误结果结束。默认不处理暂停。
func WithAutoResolve(fn func(ctx context.Context, reqs []agent.Requirement) []agent.Resolution, maxResumes int) ServeOption {
	return func(c *serveConfig) {
		c.resolve = fn
		if maxResumes <= 0 {
			maxResumes = 8
		}
		c.maxResumes = maxResumes
	}
}

// ServeAgent 把 a 注册为 srv 上的一个 MCP 工具:入参 {"input": "..."},结果为 agent 的最终回复。
// 每次调用是一次独立运行,不保留会话。客户端带 progress token 时,
// agent 每完成一次工具调用发送一条进度通知。agent 出错或暂停且无法决议时返回 IsError 结果。
func ServeAgent(srv *mcp.Server, a agent.Agent, opts ...ServeOption) {
	info := a.Info()
	cfg := serveConfig{name: info.Name, desc: info.Description}
	for _, o := range opts {
		o(&cfg)
	}
	if cfg.name == "" {
		cfg.name = "agent"
	}
	if cfg.request == nil {
		cfg.request = func(_ context.Context, input string) llm.Request {
			return llm.Request{Messages: []llm.Message{{Role: llm.User, Content: input}}}
		}
	}
	mcp.AddTool(srv, &mcp.Tool{Name: cfg.name, Description: cfg.desc},
		func(ctx context.Context, req *mcp.CallToolRequest, in AgentInput) (*mcp.CallToolResult, any, error) {
			if strings.TrimSpace(in.Input) == "" {
				return errorResult("input is required"), nil, nil
			}
			observe := progress(ctx, req)
			out := agent.CollectOutcome(observeSeq(a.Run(ctx, cfg.request(ctx, in.Input)), observe))
			for resumes := 0; out.IsPaused(); resumes++ {
				var res []agent.Resolution
				if cfg.resolve != nil && resumes < cfg.maxResumes {
					res = cfg.resolve(ctx, out.Requirements)
				}
				if len(res) == 0 {
					return errorResult("agent 暂停等待人工处理,无法在本次调用内完成: " + describeRequirements(out.Requirements)), nil, nil
				}
				out = agent.CollectOutcome(observeSeq(a.Continue(ctx, out.RunID, res), observe))
			}
			resp, err := out.Final()
			if err != nil {
				return errorResult(err.Error()), nil, nil
			}
			if resp == nil {
				return mcp.Text(""), nil, nil
			}
			return mcp.Text(resp.Content), nil, nil
		})
}

func errorResult(msg string) *mcp.CallToolResult {
	r := mcp.Text(msg)
	r.IsError = true
	return r
}

func describeRequirements(reqs []agent.Requirement) string {
	parts := make([]string, len(reqs))
	for i, r := range reqs {
		parts[i] = fmt.Sprintf("%s(%s)", r.ToolCall.Name, compactJSON(r.ToolCall.Arguments))
	}
	return strings.Join(parts, ", ")
}

func compactJSON(raw json.RawMessage) string {
	var b bytes.Buffer
	if err := json.Compact(&b, raw); err != nil {
		return string(raw)
	}
	return b.String()
}

// progress 返回把工具调用进度发给客户端的回调;客户端没有 progress token 时返回 nil。
func progress(ctx context.Context, req *mcp.CallToolRequest) func(agent.Event) {
	if req == nil || req.Params == nil || req.Session == nil {
		return nil
	}
	token := req.Params.GetProgressToken()
	if token == nil {
		return nil
	}
	n := 0
	return func(ev agent.Event) {
		if ev.Type != agent.EventToolResult || ev.ToolCall == nil {
			return
		}
		n++
		_ = req.Session.NotifyProgress(ctx, &sdk.ProgressNotificationParams{
			ProgressToken: token,
			Progress:      float64(n),
			Message:       "完成工具调用 " + ev.ToolCall.Name,
		})
	}
}

func observeSeq(seq iter.Seq2[agent.Event, error], fn func(agent.Event)) iter.Seq2[agent.Event, error] {
	if fn == nil {
		return seq
	}
	return func(yield func(agent.Event, error) bool) {
		for ev, err := range seq {
			fn(ev)
			if !yield(ev, err) {
				return
			}
		}
	}
}
