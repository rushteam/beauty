package workflow

import (
	"context"
	"errors"
	"time"

	"github.com/rushteam/beauty/contrib/llm/agent"
)

// NodeTrace 记录一次节点尝试;按 FailurePolicy 重试时每次尝试各一条。
type NodeTrace struct {
	RunID    string
	Workflow string
	Node     NodeID
	Step     int  // 主流程步号;扇出分支为发起扇出那一步的步号
	Attempt  int  // 第几次尝试,从 1 开始
	Branch   bool // 是否为扇出分支
	Start    time.Time
	Duration time.Duration
	RouteKey string
	Err      error // 节点返回的错误;停在人工关口时为 *InterruptError
}

// Paused 报告该次尝试是否停在人工关口。
func (t NodeTrace) Paused() bool {
	_, ok := errors.AsType[*InterruptError](t.Err)
	return ok
}

// WithNodeTrace 在每次节点尝试结束后回调,可用于日志、耗时统计与执行看板。
// 扇出分支并发执行,fn 需并发安全。
func WithNodeTrace(fn func(ctx context.Context, t NodeTrace)) EngineOption {
	return func(e *Engine) { e.traceFn = fn }
}

// WithTracer 为每次节点尝试创建 agent.SpanWorkflow 类型的 span(名为 "workflow.node"),
// 节点内的模型/Agent 调用沿 ctx 成为其子 span。与 agent.OTelMiddleware 共用 Tracer 实现。
func WithTracer(t agent.Tracer) EngineOption {
	return func(e *Engine) { e.tracer = t }
}

// attempt 执行一次节点函数并上报 span 与 NodeTrace。
func (e *Engine) attempt(ctx context.Context, node *Node, state *State, t NodeTrace) (string, error) {
	if e.tracer == nil && e.traceFn == nil {
		return node.Func(ctx, state)
	}
	t.RunID, _ = ctx.Value(runKey{}).(string)
	t.Workflow = e.workflow.ID
	t.Node = node.ID
	var span agent.Span
	if e.tracer != nil {
		ctx, span = e.tracer.Start(ctx, "workflow.node", agent.SpanWorkflow)
		span.SetAttribute("workflow.id", t.Workflow)
		span.SetAttribute("workflow.run_id", t.RunID)
		span.SetAttribute("workflow.node", string(t.Node))
		span.SetAttribute("workflow.step", t.Step)
		span.SetAttribute("workflow.attempt", t.Attempt)
		if t.Branch {
			span.SetAttribute("workflow.branch", true)
		}
	}
	t.Start = time.Now()
	key, err := node.Func(ctx, state)
	t.Duration = time.Since(t.Start)
	t.RouteKey, t.Err = key, err
	if span != nil {
		if key != "" {
			span.SetAttribute("workflow.route_key", key)
		}
		if t.Paused() {
			span.SetAttribute("workflow.paused", true)
		} else if err != nil {
			span.RecordError(err)
		}
		span.End()
	}
	if e.traceFn != nil {
		e.traceFn(ctx, t)
	}
	return key, err
}
