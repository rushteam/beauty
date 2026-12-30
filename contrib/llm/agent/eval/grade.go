package eval

import (
	"iter"
	"strings"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
)

// GradeOutcome 按终态 RunOutcome 评级:
//   - Error / Cancelled → Failed;
//   - VerifyLoop 耗尽轮次仍未通过 → Failed,返工后通过 → Reworked;
//   - Done 且历史里有工具报错(工具结果以 "error:" 开头)→ Reworked;
//   - Done 且无工具报错 → Clean;
//   - Paused / Running 尚未结束,ok=false。
//
// RunOutcome 看不到流式重新生成、用户插话等信号;需要更细的评级用 Tracker 消费事件流。
func GradeOutcome(o agent.RunOutcome) (g Grade, ok bool) {
	switch o.Status {
	case agent.StatusDone:
		if v := o.Verification; v != nil {
			if !v.Passed {
				return Failed, true
			}
			if v.Round > 1 {
				return Reworked, true
			}
		}
		for _, m := range o.Messages {
			if m.Role == llm.Tool && isToolError(m.Content) {
				return Reworked, true
			}
		}
		return Clean, true
	case agent.StatusError, agent.StatusCancelled:
		return Failed, true
	default:
		return 0, false
	}
}

// Tracker 从 agent.Runner 或 workflow.Engine 的事件流评级。零值可用,非并发安全。
//
// 计为返工的信号:工具报错、流式输出被丢弃重来(EventDiscard)、用户中途插话纠偏(EventSteer)、
// 工作流节点失败后返工(EventStep 且 Result == "rework")。
// 暂停(人工审批、工作流关口)不是终态:同一个 Tracker 可以继续观察 Continue / Resume 的事件流,
// 整个 run 结束后再取 Grade。
type Tracker struct {
	reworks int
	done    bool
	failed  bool
}

// Observe 计入一个事件;err 非 nil 视为失败终态。
func (t *Tracker) Observe(ev agent.Event, err error) {
	if err != nil {
		t.failed = true
		return
	}
	switch ev.Type {
	case agent.EventVerification:
		if v := ev.Verification; v != nil && !v.Passed && !v.Exhausted {
			t.reworks++
		}
	case agent.EventToolResult:
		if isToolError(ev.Result) {
			t.reworks++
		}
	case agent.EventDiscard, agent.EventSteer:
		t.reworks++
	case agent.EventStep:
		if ev.Result == "rework" && ev.Err != nil {
			t.reworks++
		}
	case agent.EventError:
		t.failed = true
	case agent.EventFinal:
		t.done = true
		if v := ev.Verification; v != nil {
			t.failed = t.failed || !v.Passed
			t.reworks = max(t.reworks, v.Round-1)
		}
	}
}

// Reworks 返回已观察到的返工信号次数。
func (t *Tracker) Reworks() int { return t.reworks }

// Grade 返回评级;run 尚未结束(没有 Final / Error)时 ok=false。
func (t *Tracker) Grade() (g Grade, ok bool) {
	switch {
	case t.failed:
		return Failed, true
	case !t.done:
		return 0, false
	case t.reworks > 0:
		return Reworked, true
	default:
		return Clean, true
	}
}

// Track 透传事件流并逐个交给 t.Observe,用于在不改变消费方式的前提下评级:
//
//	var t eval.Tracker
//	out := agent.CollectOutcome(eval.Track(runner.Run(ctx, req), &t))
//	if g, ok := t.Grade(); ok { arm.Add(g) }
func Track(seq iter.Seq2[agent.Event, error], t *Tracker) iter.Seq2[agent.Event, error] {
	return func(yield func(agent.Event, error) bool) {
		for ev, err := range seq {
			t.Observe(ev, err)
			if !yield(ev, err) {
				return
			}
		}
	}
}

func isToolError(result string) bool { return strings.HasPrefix(result, "error:") }
