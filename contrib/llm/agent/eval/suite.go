package eval

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
)

// Case 是一条可重放的任务。Check 用确定性规则或裁判验收回复。
// WantTools 为 nil 时跳过选工具评测,空切片表示不应调用工具。忽略顺序,保留重复次数。
type Case struct {
	Name      string
	Request   llm.Request
	WantTools []string
	Check     func(context.Context, *llm.Response) error
}

// Sample 保留单次执行和验收结果。Grade 同时考虑运行、校验与用例断言。
// Latency 仅计入 Agent 执行时间,不含外部 Check。
type Sample struct {
	Outcome    agent.RunOutcome
	Grade      Grade
	Latency    time.Duration
	Tools      []string
	ToolErrors int
	CheckErr   error
}

// Summary 汇总单组样本。工具选择准确率按有 WantTools 的用例计算。
type Summary struct {
	Arm
	Usage                  llm.Usage
	Latency                time.Duration
	ToolCalls, ToolErrors  int
	ToolCases, ToolMatches int
}

func (s Summary) SuccessRate() float64 {
	if s.Runs == 0 {
		return 0
	}
	return float64(s.Clean+s.Reworked) / float64(s.Runs)
}

func (s Summary) ToolAccuracy() float64 {
	if s.ToolCases == 0 {
		return 0
	}
	return float64(s.ToolMatches) / float64(s.ToolCases)
}

type Pair struct {
	Name                string
	Baseline, Candidate Sample
}

type Report struct {
	Cases               []Pair
	Baseline, Candidate Summary
}

// Suite 依次给两组运行相同的用例。请用隔离的会话和无副作用工具。
// 未完成(含等待审批)计失败。单例失败保留在报告中,上下文取消则返回已完成的配对。
type Suite struct {
	Cases               []Case
	Baseline, Candidate agent.Agent
	Evaluators          []Evaluator
}

// Evaluator 是两组共享的验收规则,可检查工具轨迹、延迟或 token 预算。
type Evaluator func(context.Context, Case, Sample) error

func (s Suite) Run(ctx context.Context) (Report, error) {
	var report Report
	if s.Baseline == nil || s.Candidate == nil || len(s.Cases) == 0 || slices.ContainsFunc(s.Evaluators, func(e Evaluator) bool { return e == nil }) {
		return report, errors.New("eval: need two agents, nonempty cases and non-nil evaluators")
	}
	for _, c := range s.Cases {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		pair := Pair{Name: c.Name}
		for i, a := range []agent.Agent{s.Baseline, s.Candidate} {
			sample := s.runCase(ctx, a, c)
			if err := ctx.Err(); err != nil {
				return report, err
			}
			if i == 0 {
				pair.Baseline = sample
			} else {
				pair.Candidate = sample
			}
		}
		report.Cases = append(report.Cases, pair)
		report.Baseline.add(c, pair.Baseline)
		report.Candidate.add(c, pair.Candidate)
	}
	return report, nil
}

func (s Suite) runCase(ctx context.Context, a agent.Agent, c Case) Sample {
	var sample Sample
	var tr Tracker
	req := c.Request.Clone()
	start := time.Now()
	sample.Outcome = agent.CollectOutcome(func(yield func(agent.Event, error) bool) {
		for ev, err := range Track(a.Run(ctx, req), &tr) {
			if ev.Type == agent.EventToolStart && ev.ToolCall != nil {
				sample.Tools = append(sample.Tools, ev.ToolCall.Name)
			}
			if ev.Type == agent.EventToolResult && isToolError(ev.Result) {
				sample.ToolErrors++
			}
			if !yield(ev, err) {
				return
			}
		}
	})
	sample.Latency = time.Since(start)
	grade, ok := tr.Grade()
	if !ok || !sample.Outcome.IsDone() || sample.Outcome.Response == nil {
		return sample
	}
	sample.Grade = grade
	if c.WantTools != nil && !sameTools(c.WantTools, sample.Tools) {
		sample.CheckErr = fmt.Errorf("eval: tools %v, want %v", sample.Tools, c.WantTools)
	}
	if c.Check != nil {
		sample.CheckErr = errors.Join(sample.CheckErr, c.Check(ctx, sample.Outcome.Response))
	}
	for _, check := range s.Evaluators {
		sample.CheckErr = errors.Join(sample.CheckErr, check(ctx, c, sample))
	}
	if sample.CheckErr != nil {
		sample.Grade = Failed
	}
	return sample
}

func sameTools(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

func (s *Summary) add(c Case, r Sample) {
	s.Arm.Add(r.Grade)
	s.Usage = s.Usage.Add(r.Outcome.Usage)
	s.Latency += r.Latency
	s.ToolCalls += len(r.Tools)
	s.ToolErrors += r.ToolErrors
	if c.WantTools != nil {
		s.ToolCases++
		if r.Outcome.IsDone() && sameTools(c.WantTools, r.Tools) {
			s.ToolMatches++
		}
	}
}
