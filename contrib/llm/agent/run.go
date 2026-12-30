package agent

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent/checkpoint"
	"github.com/rushteam/beauty/contrib/llm/agent/compaction"
)

var _ Agent = (*Runner)(nil)

// 消费方提前退出时取消模型和工具调用。并发工具事件已经由 execToolCalls 串行化。
// 取消后底层还可能执行收尾逻辑,不能再次调用已返回 false 的 yield。
func stopOnBreak(cancel context.CancelFunc, yield func(Event, error) bool) func(Event, error) bool {
	stopped := false
	return func(ev Event, err error) bool {
		if !stopped && !yield(ev, err) {
			stopped = true
			cancel()
		}
		return !stopped
	}
}

// Run 启动工具循环,返回事件流;终态为 EventFinal / EventPaused / EventError。
func (r *Runner) Run(ctx context.Context, req llm.Request, opts ...Option) iter.Seq2[Event, error] {
	core := r.coreRunFunc()
	fn := core
	for _, mw := range r.Middlewares {
		fn = mw(fn)
	}
	return fn(ctx, req, opts...)
}

// Continue 恢复暂停的 run,返回事件流。
func (r *Runner) Continue(ctx context.Context, runID string, resolutions []Resolution, opts ...Option) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		yield = stopOnBreak(cancel, yield)
		r.ensureStore()

		maxSteps := r.MaxSteps
		if maxSteps <= 0 {
			maxSteps = DefaultMaxSteps
		}
		extraTools := []Tool(nil)
		reqCopy := reqFromContinueOpts(opts)
		applyOptions(&reqCopy, &extraTools, &maxSteps, opts)
		tools := r.Tools
		if len(extraTools) > 0 {
			tools = append(append([]Tool(nil), r.Tools...), extraTools...)
		}

		tt, tid := triggerFrom(ctx)
		emit := func(e Event) {
			e.AgentName = r.Name
			e.TriggerType = tt
			e.TriggerID = tid
			yield(e, nil)
		}

		leaseCtx, release, err := r.claimRun(ctx, runID)
		if err != nil {
			out := leaseError(runID, err)
			yield(Event{Type: EventError, RunID: runID, Err: out.Err, AgentName: r.Name, TriggerType: tt, TriggerID: tid}, out.Err)
			return
		}
		defer release()
		tools, err = r.attachContextTools(leaseCtx, runID, tools)
		if err != nil {
			release()
			yield(Event{Type: EventError, RunID: runID, Err: err, AgentName: r.Name, TriggerType: tt, TriggerID: tid}, err)
			return
		}
		out := r.continueLoop(leaseCtx, runID, resolutions, emit, tools, maxSteps)
		if out.Status != StatusPaused {
			r.forgetContextTools(runID)
		}
		if out.Status == StatusError {
			if cause := leaseStopCause(ctx, leaseCtx); cause != nil {
				out.Err = fmt.Errorf("agent: run %q stopped: %w", runID, errors.Join(cause, out.Err))
			}
		}
		ev := r.outcomeEvent(out, tt, tid)
		if out.resumed {
			ev = r.recordTerminalEvent(ctx, ev)
		}
		release() // 先释放再产出终态事件:调用方可能在循环体内立即 Continue 该 run
		yield(ev, out.Err)
	}
}

func reqFromContinueOpts(opts []Option) llm.Request {
	var req llm.Request
	applyOptions(&req, nil, new(int), opts)
	return req
}

func (r *Runner) coreRunFunc() AgentRunFunc {
	return func(ctx context.Context, req llm.Request, opts ...Option) iter.Seq2[Event, error] {
		return func(yield func(Event, error) bool) {
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			yield = stopOnBreak(cancel, yield)
			r.ensureStore()

			maxSteps := r.MaxSteps
			if maxSteps <= 0 {
				maxSteps = DefaultMaxSteps
			}
			extraTools := []Tool(nil)
			applyOptions(&req, &extraTools, &maxSteps, opts)

			tools := r.Tools
			if len(extraTools) > 0 {
				tools = append(append([]Tool(nil), r.Tools...), extraTools...)
			}
			var ctxTools []Tool

			if r.HistoryProv != nil {
				msgs, sysExtra, err := r.HistoryProv.Invoking(ctx, r.sessionID(ctx))
				if err != nil {
					yield(Event{}, err)
					return
				}
				if len(msgs) > 0 {
					marked := llm.MarkSource(msgs, llm.SourceHistory)
					req.Messages = append(marked, req.Messages...)
				}
				if sysExtra != "" {
					req.System = joinSys(req.System, sysExtra)
				}
			}

			for _, cp := range r.ContextProvs {
				msgs, more, err := cp.Invoking(ctx, &req)
				if err != nil {
					yield(Event{}, err)
					return
				}
				if len(msgs) > 0 {
					marked := llm.MarkSource(msgs, llm.SourceContext)
					req.Messages = append(req.Messages, marked...)
				}
				ctxTools = append(ctxTools, more...)
			}
			if len(ctxTools) > 0 {
				tools = append(tools, ctxTools...)
			}

			runID := newRunID()
			r.rememberContextTools(runID, ctxTools)
			frame := checkpoint.FrameFrom(ctx)
			frame.RunID = runID
			if frame.AgentName == "" {
				frame.AgentName = r.Name
			}
			ctx = checkpoint.WithFrame(ctx, frame)

			tt, tid := triggerFrom(ctx)
			emit := func(e Event) {
				e.AgentName = r.Name
				e.TriggerType = tt
				e.TriggerID = tid
				yield(e, nil)
			}

			leaseCtx, release, err := r.claimRun(ctx, runID)
			if err != nil {
				out := leaseError(runID, err)
				yield(Event{Type: EventError, RunID: runID, Err: out.Err, AgentName: r.Name, TriggerType: tt, TriggerID: tid}, out.Err)
				return
			}
			defer release()
			outcome := r.runLoop(leaseCtx, runID, req, nil, 1, emit, tools, maxSteps)
			if outcome.Status == StatusError {
				if cause := leaseStopCause(ctx, leaseCtx); cause != nil {
					outcome.Err = fmt.Errorf("agent: run %q stopped: %w", runID, errors.Join(cause, outcome.Err))
				}
			}
			ev := r.recordTerminalEvent(ctx, r.outcomeEvent(outcome, tt, tid))
			release() // 先释放再产出终态事件:调用方可能在循环体内立即 Continue 该 run
			if outcome.Status != StatusPaused {
				r.forgetContextTools(runID)
			}

			for _, cp := range r.ContextProvs {
				_ = cp.Invoked(ctx, &outcome)
			}
			if r.HistoryProv != nil && outcome.Status == StatusDone {
				persistable := llm.ExcludeSource(outcome.Messages, llm.SourceHistory, llm.SourceContext, llm.SourceMiddleware)
				_ = r.HistoryProv.Invoked(ctx, r.sessionID(ctx), persistable)
			}

			yield(ev, outcome.Err)
		}
	}
}

func (r *Runner) outcomeEvent(out RunOutcome, tt TriggerType, tid string) Event {
	ev := Event{
		Type: EventError, Step: out.step, Response: out.Response, RunID: out.RunID, Err: out.Err,
		AgentName: r.Name, TriggerType: tt, TriggerID: tid,
	}
	switch out.Status {
	case StatusDone:
		ev.Type = EventFinal
	case StatusPaused:
		ev.Type, ev.Requirements = EventPaused, out.Requirements
	}
	return ev
}

func (r *Runner) continueLoop(ctx context.Context, runID string, resolutions []Resolution, emit func(Event), tools []Tool, maxSteps int) (out RunOutcome) {
	if runID == "" {
		return outcomeError("", nil, nil, fmt.Errorf("agent: Continue requires runID"))
	}
	snap, err := r.loadSnapshot(ctx, runID)
	if err != nil {
		return outcomeError(runID, nil, nil, err)
	}
	if snap == nil {
		return outcomeError(runID, nil, nil, fmt.Errorf("agent: unknown runID %q", runID))
	}
	if snap.Kind != "" && snap.Kind != "runner" {
		return outcomeError(runID, nil, nil, fmt.Errorf("agent: runID %q is kind %q, not runner", runID, snap.Kind))
	}

	if snap.ApprovalSession != "" && snap.ApprovalSession != r.approvalSession(ctx) {
		return outcomeError(runID, nil, snap.Messages, errors.New("agent: run belongs to another approval session"))
	}
	if snap.ChildRunID != "" && len(snap.PendingTCs) == 0 {
		r.appendCheckpoint(ctx, runID, checkpoint.NewEvent(checkpoint.TypeRunResumed, runID))
		out := r.continueNested(ctx, runID, snap, resolutions)
		out.resumed = true
		return out
	}
	byRes := map[string]Resolution{}
	for _, res := range resolutions {
		byRes[res.ID] = res
	}
	for _, req := range snap.Requirements {
		if _, ok := byRes[req.ID]; !ok {
			return outcomeError(runID, nil, snap.Messages, fmt.Errorf("agent: missing resolution for %q", req.ID))
		}
	}
	r.appendCheckpoint(ctx, runID, checkpoint.NewEvent(checkpoint.TypeRunResumed, runID))
	defer func() { out.resumed = true }()

	byName := r.toolIndexFrom(tools)
	req := snap.Request
	msgs := cloneMessages(snap.Messages)
	step := snap.Step

	emitUI := func(e Event) { r.emitEvent(ctx, runID, emit, e) }
	toolMsgs, fatal, nested := r.execPending(ctx, step, byName, snap.PendingTCs, snap.Requirements, byRes, emitUI)
	if fatal != nil {
		return outcomeError(runID, nil, msgs, fatal)
	}
	if nested != nil {
		msgs = append(msgs, toolMsgs...)
		return r.pauseNested(ctx, runID, req, msgs, nil, step, nested)
	}
	msgs = append(msgs, toolMsgs...)
	_ = r.Store.Delete(ctx, runID)
	return r.runLoop(ctx, runID, req, msgs, step+1, emit, tools, maxSteps)
}

func (r *Runner) runLoop(ctx context.Context, runID string, req llm.Request, msgs []llm.Message, startStep int, emit func(Event), tools []Tool, maxSteps int) RunOutcome {
	if r.Hooks.BeforeTurn != nil && startStep == 1 && msgs == nil {
		if err := r.Hooks.BeforeTurn(ctx, &req); err != nil {
			out := outcomeError(runID, nil, nil, err)
			r.afterTurn(ctx, &out)
			return out
		}
	}

	activeTools := tools
	if r.Scope != nil {
		activeTools = r.Scope.Filter(ctx, startStep, tools)
	}
	if r.Policy != nil {
		activeTools = r.Policy.Filter(activeTools)
	}
	defs := make([]llm.ToolDef, len(activeTools))
	byName := make(map[string]Tool, len(activeTools))
	for i, t := range activeTools {
		defs[i] = t.Def
		byName[t.Def.Name] = t
	}
	req.Tools = defs

	if r.Planner != nil && startStep == 1 && msgs == nil {
		if instr := r.Planner.BuildPlanningInstruction(&req); instr != "" {
			req.System = joinSys(req.System, instr)
		}
	}

	if msgs == nil {
		msgs = make([]llm.Message, len(req.Messages))
		copy(msgs, req.Messages)
	}

	if startStep == 1 {
		r.appendCheckpoint(ctx, runID, checkpoint.NewEvent(checkpoint.TypeRunStarted, runID).WithStep(startStep))
		for _, m := range req.Messages {
			if m.Role != llm.User {
				continue
			}
			ev := checkpoint.NewEvent(checkpoint.TypeUserMessage, runID).WithStep(0)
			ev.Message = &m
			r.appendCheckpoint(ctx, runID, ev)
		}
	}

	var last *llm.Response
	var consecutiveErrors int
	var outputRetries int
	stall := &compaction.StallGuard{Limit: r.CompactionStallLimit}
	maxConsecErrors := r.MaxConsecutiveErrors
	if maxConsecErrors <= 0 {
		maxConsecErrors = DefaultMaxConsecutiveErrors
	}

	for step := startStep; step <= maxSteps; step++ {
		if err := ctx.Err(); err != nil {
			out := outcomeError(runID, last, msgs, err)
			r.afterTurn(ctx, &out)
			return out
		}

		// 最后一轮:去掉 tools schema,让模型只能生成文本回复(优雅收尾,不再粗暴 ErrMaxSteps)
		isLastStep := step == maxSteps
		if isLastStep {
			req.Tools = nil
		} else if r.Scope != nil {
			activeTools = r.Scope.Filter(ctx, step, tools)
			if r.Policy != nil {
				activeTools = r.Policy.Filter(activeTools)
			}
			defs = make([]llm.ToolDef, len(activeTools))
			byName = make(map[string]Tool, len(activeTools))
			for i, t := range activeTools {
				defs[i] = t.Def
				byName[t.Def.Name] = t
			}
			req.Tools = defs
		}

		for _, m := range r.Mailbox.drainSteer() {
			msgs = append(msgs, llm.Message{Role: llm.User, Content: m, Source: llm.SourceUser})
			r.emitEvent(ctx, runID, emit, Event{Type: EventSteer, Step: step, Result: m, RunID: runID})
		}
		reminder := r.Mailbox.drainInject()

		req.Messages = msgs
		if r.Hooks.BeforeModel != nil {
			if err := r.Hooks.BeforeModel(ctx, step, &req); err != nil {
				out := outcomeError(runID, last, msgs, err)
				r.afterTurn(ctx, &out)
				return out
			}
			msgs = req.Messages
		}
		if r.Compaction != nil {
			compact, err := r.Compaction.Compact(ctx, req.Messages)
			if err == nil {
				err = stall.Observe(req.Messages, compact)
			}
			if err != nil {
				out := outcomeError(runID, last, msgs, err)
				r.afterTurn(ctx, &out)
				return out
			}
			req.Messages = compact
		}
		filled, err := FillMissingToolResults(ctx, req.Messages, r.MissingToolResult)
		if err != nil {
			out := outcomeError(runID, last, msgs, err)
			r.afterTurn(ctx, &out)
			return out
		}
		req.Messages = filled
		msgs = filled

		var modelEmit func(Event)
		if emit != nil || r.Hooks.OnChunk != nil {
			modelEmit = func(e Event) { r.emitEvent(ctx, runID, emit, e) }
		}
		resp, err := r.callModelRecover(ctx, &req, reminder, step, modelEmit)
		if err != nil {
			out := outcomeError(runID, last, msgs, err)
			r.afterTurn(ctx, &out)
			return out
		}
		if r.Planner != nil {
			resp = r.Planner.ProcessPlanningResponse(step, resp)
		}
		last = resp
		if r.Hooks.AfterModel != nil {
			if err := r.Hooks.AfterModel(ctx, step, resp); err != nil {
				out := outcomeError(runID, last, msgs, err)
				r.afterTurn(ctx, &out)
				return out
			}
		}
		r.emitEvent(ctx, runID, emit, Event{Type: EventStep, Step: step, Response: resp, RunID: runID})
		if err := ctx.Err(); err != nil {
			out := outcomeError(runID, last, msgs, err)
			r.afterTurn(ctx, &out)
			return out
		}

		if len(resp.ToolCalls) == 0 {
			if verr := r.checkOutput(resp.Content); verr != nil {
				if outputRetries < r.outputRetryLimit() {
					outputRetries++
					msgs = append(msgs,
						llm.Message{Role: llm.Assistant, Content: resp.Content, Source: llm.SourceModel},
						llm.Message{Role: llm.User, Content: "输出不符合要求:" + verr.Error() + "。请只输出符合 schema 的 JSON。", Source: llm.SourceMiddleware},
					)
					continue
				}
				out := outcomeError(runID, resp, msgs, fmt.Errorf("%w: %v", ErrOutputSchema, verr))
				r.afterTurn(ctx, &out)
				return out
			}
			_ = r.Store.Delete(ctx, runID)
			out := outcomeDone(runID, resp, msgs)
			out.step = step
			r.afterTurn(ctx, &out)
			return out
		}

		msgs = append(msgs, llm.Message{
			Role:      llm.Assistant,
			Content:   resp.Content,
			ToolCalls: resp.ToolCalls,
			Source:    llm.SourceModel,
		})

		if reqs := r.askRequirements(ctx, byName, resp.ToolCalls); len(reqs) > 0 {
			snap := &RunSnapshot{
				Kind:            "runner",
				Request:         req,
				Messages:        cloneMessages(msgs),
				PendingTCs:      append([]llm.ToolCall{}, resp.ToolCalls...),
				Requirements:    reqs,
				Step:            step,
				ApprovalSession: r.approvalSession(ctx),
			}
			if err := r.saveCheckpoint(ctx, runID, snap); err != nil {
				out := outcomeError(runID, last, msgs, err)
				r.afterTurn(ctx, &out)
				return out
			}
			out := outcomePaused(runID, resp, msgs, reqs)
			out.step = step
			r.afterTurn(ctx, &out)
			return out
		}

		emitUI := func(e Event) { r.emitEvent(ctx, runID, emit, e) }
		toolMsgs, fatal, nested := r.runTools(ctx, step, byName, resp.ToolCalls, emitUI)
		for i := range toolMsgs {
			toolMsgs[i].Source = llm.SourceTool
		}
		if fatal != nil {
			var np *NestedPauseError
			if errors.As(fatal, &np) {
				msgs = append(msgs, toolMsgs...)
				return r.pauseNested(ctx, runID, req, msgs, resp, step, np)
			}
			out := outcomeError(runID, last, msgs, fatal)
			r.afterTurn(ctx, &out)
			return out
		}
		if nested != nil {
			msgs = append(msgs, toolMsgs...)
			return r.pauseNested(ctx, runID, req, msgs, resp, step, nested)
		}
		msgs = append(msgs, toolMsgs...)

		// 连续工具错误熔断:如果本轮所有工具都失败,计数器递增
		allFailed := true
		for _, tm := range toolMsgs {
			if tm.Role == llm.Tool && !strings.HasPrefix(tm.Content, "error:") {
				allFailed = false
				break
			}
		}
		if allFailed && len(toolMsgs) > 0 {
			consecutiveErrors++
			if consecutiveErrors >= maxConsecErrors {
				out := outcomeError(runID, last, msgs, ErrConsecutiveErrors)
				r.afterTurn(ctx, &out)
				return out
			}
		} else {
			consecutiveErrors = 0
		}
	}
	// maxSteps 到达但最后一步(无 tools)模型仍未给出无工具回复——不应到这里
	out := outcomeError(runID, last, msgs, ErrMaxSteps)
	r.afterTurn(ctx, &out)
	return out
}

func (r *Runner) toolIndexFrom(tools []Tool) map[string]Tool {
	byName := make(map[string]Tool, len(tools))
	for _, t := range tools {
		byName[t.Def.Name] = t
	}
	return byName
}

func (r *Runner) callModel(ctx context.Context, req llm.Request, step int, emit func(Event)) (*llm.Response, error) {
	if emit == nil && r.Hooks.OnChunk == nil {
		return r.Client.Generate(ctx, req)
	}
	maxRegen := r.recovery().MaxRegenerations
	for regen := 0; ; regen++ {
		resp, partial, err := r.streamOnce(ctx, req, step, emit)
		if err == nil {
			return resp, nil
		}
		if !partial || regen >= maxRegen || ctx.Err() != nil || !llm.IsTransient(err) {
			return nil, err
		}
		if emit != nil {
			emit(Event{Type: EventDiscard, Step: step, Err: err})
		}
	}
}

// streamOnce 流式调用一次模型。partial 表示失败前是否已产出过内容。
func (r *Runner) streamOnce(ctx context.Context, req llm.Request, step int, emit func(Event)) (resp *llm.Response, partial bool, err error) {
	var content strings.Builder
	var thinking strings.Builder
	var toolCalls []llm.ToolCall
	var usage llm.Usage

	for c, err := range r.Client.Stream(ctx, req) {
		if err != nil {
			return nil, partial, err
		}
		if err := ctx.Err(); err != nil {
			return nil, partial, err
		}
		if c.Delta != "" || c.ThinkingDelta != "" || len(c.ToolCalls) > 0 {
			partial = true
		}
		if r.Hooks.OnChunk != nil {
			if err := r.Hooks.OnChunk(ctx, step, &c); err != nil {
				return nil, partial, err
			}
		}
		if c.Delta != "" {
			content.WriteString(c.Delta)
			if emit != nil {
				emit(Event{Type: EventToken, Step: step, Result: c.Delta})
			}
		}
		if c.ThinkingDelta != "" {
			thinking.WriteString(c.ThinkingDelta)
		}
		if len(c.ToolCalls) > 0 {
			toolCalls = c.ToolCalls
		}
		if c.Usage != nil {
			usage = *c.Usage
		}
		if c.Thinking != "" {
			thinking.Reset()
			thinking.WriteString(c.Thinking)
		}
	}

	if content.Len() == 0 && len(toolCalls) == 0 && thinking.Len() == 0 {
		resp, err := r.Client.Generate(ctx, req)
		return resp, false, err
	}
	return &llm.Response{
		Content:   content.String(),
		ToolCalls: toolCalls,
		Usage:     usage,
		Model:     req.Model,
		Thinking:  thinking.String(),
	}, partial, nil
}

func joinSys(base, extra string) string {
	if base == "" {
		return extra
	}
	return base + "\n\n" + extra
}

func (r *Runner) sessionID(ctx context.Context) string {
	if r.SessionID != "" {
		return r.SessionID
	}
	return r.Name
}

// collectMemberRun 消费子 Agent 事件流,转发中间事件,返回终态 RunOutcome。
func collectMemberRun(ctx context.Context, a Agent, req llm.Request, emit func(Event), opts ...Option) RunOutcome {
	for ev, err := range a.Run(ctx, req, opts...) {
		if err != nil {
			return outcomeError("", nil, nil, err)
		}
		switch ev.Type {
		case EventFinal:
			return outcomeDone(ev.RunID, ev.Response, nil)
		case EventPaused:
			return outcomePaused(ev.RunID, ev.Response, nil, ev.Requirements)
		case EventError:
			return outcomeError(ev.RunID, ev.Response, nil, ev.Err)
		default:
			if emit != nil {
				emit(ev)
			}
		}
	}
	return outcomeError("", nil, nil, errors.New("agent: run ended without terminal event"))
}

// collectMemberContinue 同 collectMemberRun,用于 Continue。
func collectMemberContinue(ctx context.Context, a Agent, runID string, resolutions []Resolution, emit func(Event), opts ...Option) RunOutcome {
	for ev, err := range a.Continue(ctx, runID, resolutions, opts...) {
		if err != nil {
			return outcomeError(runID, nil, nil, err)
		}
		switch ev.Type {
		case EventFinal:
			return outcomeDone(ev.RunID, ev.Response, nil)
		case EventPaused:
			return outcomePaused(ev.RunID, ev.Response, nil, ev.Requirements)
		case EventError:
			return outcomeError(ev.RunID, ev.Response, nil, ev.Err)
		default:
			if emit != nil {
				emit(ev)
			}
		}
	}
	return outcomeError(runID, nil, nil, errors.New("agent: continue ended without terminal event"))
}

// rememberContextTools 记下本轮 ContextProvider 注入的工具,供同进程 Continue 挂回。
func (r *Runner) rememberContextTools(runID string, tools []Tool) {
	if runID == "" || len(tools) == 0 {
		return
	}
	cp := make([]Tool, len(tools))
	copy(cp, tools)
	r.contextTools.Store(runID, cp)
}

func (r *Runner) forgetContextTools(runID string) {
	if runID != "" {
		r.contextTools.Delete(runID)
	}
}

// attachContextTools 在 Continue 时挂回 ContextProvider 工具。
// 同进程优先用暂停时缓存的实例(保留闭包状态,如 RAG 引用编号);
// 跨进程没有缓存时重新 Invoking,只取工具、丢弃消息,避免重复注入上下文。
func (r *Runner) attachContextTools(ctx context.Context, runID string, tools []Tool) ([]Tool, error) {
	if v, ok := r.contextTools.Load(runID); ok {
		return append(tools, v.([]Tool)...), nil
	}
	if len(r.ContextProvs) == 0 {
		return tools, nil
	}
	snap, err := r.loadSnapshot(ctx, runID)
	if err != nil {
		return nil, err
	}
	req := llm.Request{}
	if snap != nil {
		req = snap.Request
		if len(req.Messages) == 0 {
			req.Messages = snap.Messages
		}
	}
	var ctxTools []Tool
	for _, cp := range r.ContextProvs {
		reqCopy := req
		_, more, err := cp.Invoking(ctx, &reqCopy)
		if err != nil {
			return nil, fmt.Errorf("agent: restore context tools: %w", err)
		}
		ctxTools = append(ctxTools, more...)
	}
	r.rememberContextTools(runID, ctxTools)
	return append(tools, ctxTools...), nil
}
