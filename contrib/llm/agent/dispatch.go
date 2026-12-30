package agent

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"sync"

	"github.com/rushteam/beauty/contrib/llm"
)

// Router 把请求交给一个预先注册的 Agent。未知分类可显式指定 Fallback。
// 续跑使用原来的分支,不会重新分类。暂停映射仅保留在当前实例。
type Router struct {
	Name     string
	Route    func(context.Context, llm.Request) (string, error)
	Routes   map[string]Agent
	Fallback Agent
	dispatch
}

func (r *Router) Info() Info { return Info{Name: r.Name, Description: "router"} }

func (r *Router) Run(ctx context.Context, req llm.Request, opts ...Option) iter.Seq2[Event, error] {
	return r.start(ctx, req, opts, func() (Agent, error) {
		if r.Route == nil {
			return nil, errors.New("agent: missing route function")
		}
		key, err := r.Route(ctx, req.Clone())
		if err != nil {
			return nil, fmt.Errorf("agent: classify: %w", err)
		}
		target, ok := r.Routes[key]
		if !ok {
			target = r.Fallback
		}
		if target == nil {
			return nil, fmt.Errorf("agent: no route for %q", key)
		}
		return target, nil
	})
}

// Task 的 Worker 必须在 Orchestrator.Workers 中。模型只负责提出任务和输入。
type Task struct {
	Worker string `json:"worker"`
	Input  string `json:"input"`
}

// Orchestrator 在每次请求时生成任务,校验整个计划后再有界并发执行。
// 默认最多 16 个任务、4 个并发。按计划顺序合并,默认任一分支缺失即报错。
// 自定义 Combine 可处理 nil 分支。暂停映射仅保留在当前实例。
type Orchestrator struct {
	Name        string
	Plan        func(context.Context, llm.Request) ([]Task, error)
	Workers     map[string]Agent
	MaxTasks    int
	MaxParallel int
	Combine     Combiner
	dispatch
}

func (o *Orchestrator) Info() Info { return Info{Name: o.Name, Description: "orchestrator-workers"} }

func (o *Orchestrator) Run(ctx context.Context, req llm.Request, opts ...Option) iter.Seq2[Event, error] {
	return o.start(ctx, req, opts, func() (Agent, error) {
		if o.Plan == nil {
			return nil, errors.New("agent: missing plan function")
		}
		tasks, err := o.Plan(ctx, req.Clone())
		if err != nil {
			return nil, fmt.Errorf("agent: plan: %w", err)
		}
		limit := o.MaxTasks
		if limit <= 0 {
			limit = 16
		}
		if len(tasks) == 0 || len(tasks) > limit {
			return nil, fmt.Errorf("agent: expected 1..%d tasks, got %d", limit, len(tasks))
		}
		n := o.MaxParallel
		if n <= 0 {
			n = 4
		}
		slots := make(chan struct{}, min(n, len(tasks)))
		p := &Parallel{Name: o.Name, Combine: o.Combine}
		if p.Combine == nil {
			p.Combine = combineTasks
		}
		for i, task := range tasks {
			worker := o.Workers[task.Worker]
			if worker == nil || strings.TrimSpace(task.Input) == "" {
				return nil, fmt.Errorf("agent: invalid task %d for worker %q", i, task.Worker)
			}
			p.Agents = append(p.Agents, &taskAgent{Agent: worker, input: task.Input, slots: slots, prefix: fmt.Sprintf("task-%d/", i)})
		}
		return p, nil
	})
}

func combineTasks(ctx context.Context, req llm.Request, results []*llm.Response) (*llm.Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for i, r := range results {
		if r == nil {
			return nil, fmt.Errorf("agent: missing result for task %d", i)
		}
	}
	return ConcatCombiner(ctx, req, results)
}

// 只给分支传入本任务。隔离审批 ID,防止不同模型使用相同的工具调用 ID。
type taskAgent struct {
	Agent
	input, prefix string
	slots         chan struct{}
}

func (t *taskAgent) Run(ctx context.Context, req llm.Request, opts ...Option) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		select {
		case t.slots <- struct{}{}:
			defer func() { <-t.slots }()
		case <-ctx.Done():
			yield(Event{Type: EventError, Err: ctx.Err()}, ctx.Err())
			return
		}
		if err := ctx.Err(); err != nil {
			yield(Event{Type: EventError, Err: err}, err)
			return
		}
		req.Messages = []llm.Message{{Role: llm.User, Content: t.input}}
		t.forward(t.Agent.Run(ctx, req, opts...), yield)
	}
}

func (t *taskAgent) Continue(ctx context.Context, id string, res []Resolution, opts ...Option) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		var local []Resolution
		for _, r := range res {
			if key, ok := strings.CutPrefix(r.ID, t.prefix); ok {
				r.ID = key
				local = append(local, r)
			}
		}
		t.forward(t.Agent.Continue(ctx, id, local, opts...), yield)
	}
}

func (t *taskAgent) forward(seq iter.Seq2[Event, error], yield func(Event, error) bool) {
	for ev, err := range seq {
		if ev.Type == EventPaused {
			ev.Requirements = slices.Clone(ev.Requirements)
			for i := range ev.Requirements {
				ev.Requirements[i].ID = t.prefix + ev.Requirements[i].ID
			}
		}
		if !yield(ev, err) {
			return
		}
	}
}

// 绑定暂停时选定的目标,恢复时无需重新调用路由或规划模型。
type dispatch struct{ paused sync.Map }

type pendingDispatch struct {
	target   Agent
	required []string
}

func (d *dispatch) start(ctx context.Context, req llm.Request, opts []Option, choose func() (Agent, error)) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		if err := ctx.Err(); err != nil {
			yield(Event{Type: EventError, Err: err}, err)
			return
		}
		a, err := choose()
		if err != nil {
			yield(Event{Type: EventError, Err: err}, err)
			return
		}
		d.forward(a, a.Run(ctx, req, opts...), yield)
	}
}

func (d *dispatch) Continue(ctx context.Context, id string, res []Resolution, opts ...Option) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		if err := ctx.Err(); err != nil {
			yield(Event{Type: EventError, RunID: id, Err: err}, err)
			return
		}
		value, ok := d.paused.LoadAndDelete(id)
		if !ok {
			err := fmt.Errorf("agent: no pending dispatch for %q", id)
			yield(Event{Type: EventError, RunID: id, Err: err}, err)
			return
		}
		pending := value.(pendingDispatch)
		for _, key := range pending.required {
			if !slices.ContainsFunc(res, func(r Resolution) bool { return r.ID == key }) {
				d.paused.Store(id, pending)
				err := fmt.Errorf("agent: missing resolution for %q", key)
				yield(Event{Type: EventError, RunID: id, Err: err}, err)
				return
			}
		}
		d.forward(pending.target, pending.target.Continue(ctx, id, res, opts...), yield)
	}
}

func (d *dispatch) forward(a Agent, seq iter.Seq2[Event, error], yield func(Event, error) bool) {
	for ev, err := range seq {
		if ev.Type == EventPaused && err == nil {
			p := pendingDispatch{target: a}
			for _, rq := range ev.Requirements {
				p.required = append(p.required, rq.ID)
			}
			d.paused.Store(ev.RunID, p)
		}
		if !yield(ev, err) {
			return
		}
	}
}
