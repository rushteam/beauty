// Package agent 是 beauty 在 contrib/llm 之上的薄 agent 循环:模型↔工具循环,直到终态、
// 步数上限或 PermitAsk 原子暂停。Run/Continue 返回 iter.Seq2[Event, error];CollectOutcome
// 可收束为 RunOutcome。审批不进 Runner 核心(产品路径显式 Continue;阻塞审批用外置 SyncHITL)。
//
// Runner / Chain / Team / Parallel / GroupChat / BestOfN / VerifyLoop 实现同一 Agent 契约,可互相嵌套。
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent/checkpoint"
	"github.com/rushteam/beauty/contrib/llm/agent/compaction"
	"github.com/rushteam/beauty/contrib/llm/schema"
)

// Permission 是工具调用权限三态。
type Permission int

const (
	// PermitAllow 直接执行(默认)。
	PermitAllow Permission = iota
	// PermitAsk 本轮若出现则整轮原子暂停,待 Continue 决议后再执行。
	PermitAsk
	// PermitDeny 策略拒绝,不执行;拒绝说明喂回模型。
	PermitDeny
)

// Tool 是一个可被模型调用的工具。Permission 控制是否可执行。
type Tool struct {
	Def        llm.ToolDef
	Call       func(ctx context.Context, args json.RawMessage) (string, error)
	Permission Permission
	// SerialGroup 非空时，同一个 Runner 中共享此组的调用互斥。同一轮内按模型给出的顺序执行。
	// 空值沿用 Runner.ParallelTools。
	SerialGroup string
	// CallPermission 为单次调用给出工具权限。Runner.Policy 仍可收紧结果。
	CallPermission func(args json.RawMessage) Permission
	// ApprovalPreview 为人工审批生成预览。Continue 执行前会重新核对。
	ApprovalPreview func(ctx context.Context, args json.RawMessage) (string, error)
	// MatchApprovalPrefix 由工具解释并验证调用参数中的命令前缀。
	MatchApprovalPrefix func(args json.RawMessage, prefix []string) bool
}

// Func 是构造 Tool 的便捷函数(默认 PermitAllow)。
func Func(name, description string, parameters json.RawMessage, call func(context.Context, json.RawMessage) (string, error)) Tool {
	return Tool{Def: llm.ToolDef{Name: name, Description: description, Parameters: parameters}, Call: call}
}

// DefaultMaxSteps 是未设置 Runner.MaxSteps 时的默认步数上限。
const DefaultMaxSteps = 8

// DefaultMaxConsecutiveErrors 是连续工具全失败轮数的默认熔断阈值。
const DefaultMaxConsecutiveErrors = 3

// TriggerType 标识一次 agent 运行(及其发出的 Event)由何种事件触发。
type TriggerType string

const (
	TriggerUser     TriggerType = "user"
	TriggerToolCall TriggerType = "tool_call"
	TriggerTransfer TriggerType = "transfer"
)

type triggerCtxKey struct{}

// WithTrigger 在 ctx 上标注触发信息,使 Event 带上 TriggerType/TriggerID。
func WithTrigger(ctx context.Context, tt TriggerType, id string) context.Context {
	return context.WithValue(ctx, triggerCtxKey{}, [2]string{string(tt), id})
}

func triggerFrom(ctx context.Context) (TriggerType, string) {
	if v, ok := ctx.Value(triggerCtxKey{}).([2]string); ok {
		return TriggerType(v[0]), v[1]
	}
	return TriggerUser, ""
}

// EventType 标识 Run 事件流中的事件种类。
type EventType string

const (
	EventToken        EventType = "token"
	EventStep         EventType = "step"
	EventVerification EventType = "verification" // VerifyLoop 每轮验收结果
	EventToolStart    EventType = "tool_start"
	EventToolResult   EventType = "tool_result"
	EventSteer        EventType = "steer"
	EventDiscard      EventType = "discard" // 本步已流出的 token 作废,随后整条重新生成;Err 为触发原因
	EventPaused       EventType = "paused"  // 等待 Continue;Requirements 非空
	EventFinal        EventType = "final"
	EventError        EventType = "error"
)

// Event 是 Run / Continue 产出的一条事件。
type Event struct {
	Verification *Verification `json:",omitempty"`
	Type         EventType
	Step         int
	Response     *llm.Response
	ToolCall     *llm.ToolCall
	Result       string
	Err          error
	RunID        string
	Requirements []Requirement

	AgentName   string
	TriggerType TriggerType
	TriggerID   string

	checkpointLog   checkpoint.EventLog
	checkpointEvent *checkpoint.Event
}

// Hooks 是分层观测/拦截点。任一回调返回 error 会中止整个 Run。
//
// 生命周期层级:
//
//	Turn (整轮)
//	  BeforeTurn → [step 1..N] → AfterTurn
//
//	Step (单步 = 一次模型调用 + 其工具调用)
//	  BeforeModel → [model call / OnChunk*] → AfterModel
//	  → BeforeTool → [exec] → AfterTool (每个工具)
//
// 全部 Waterfall 语义:
//   - BeforeModel 接收 *llm.Request,可改写 Messages/System
//   - BeforeTool 接收 *llm.ToolCall,可改写 Arguments;返回 Permission 可动态拦截
//   - AfterTool 接收 *string result,可改写工具返回值
//   - OnChunk 接收 *llm.Chunk,可改写 Delta(如敏感词过滤)
type Hooks struct {
	// --- Turn 级别 ---

	// BeforeTurn 在整轮循环开始前调用。可修改 req(如注入系统 prompt、过滤消息)。
	BeforeTurn func(ctx context.Context, req *llm.Request) error
	// AfterTurn 在整轮循环结束后调用(无论 Done/Paused/Error)。不返回 error(已不可挽回)。
	AfterTurn func(ctx context.Context, outcome *RunOutcome)

	// --- Model 级别 ---

	// BeforeModel 在每步模型调用前触发。可改写 req(waterfall:修改 Messages 即改写上下文)。
	BeforeModel func(ctx context.Context, step int, req *llm.Request) error
	// AfterModel 在每步模型调用后触发。
	AfterModel func(ctx context.Context, step int, resp *llm.Response) error

	// --- Stream 级别 ---

	// OnChunk 在流式生成的每个 chunk 到达时触发。接收 *llm.Chunk 可改写 Delta(如敏感词过滤)。
	// 返回 error 中止整个 run。仅流式模式下触发;非流式 Generate 不触发。
	OnChunk func(ctx context.Context, step int, chunk *llm.Chunk) error

	// --- Tool 级别 ---

	// BeforeTool 在工具执行前触发。接收 *llm.ToolCall 可改写 Arguments(如 PII 脱敏);
	// 返回 Permission 可动态拦截(PermitDeny=拒绝, PermitAsk=暂停审批, PermitAllow=放行)。
	BeforeTool func(ctx context.Context, step int, tc *llm.ToolCall) (Permission, error)
	// AfterTool 在工具执行后触发。接收 *string 可改写工具返回值(如过滤敏感信息)。
	AfterTool func(ctx context.Context, step int, tc llm.ToolCall, result *string) error
}

// Mailbox 是 Agent 运行中的统一注入信箱,支持用户消息和系统上下文两种角色。
//
//	mb := agent.NewMailbox(8)
//	mb.Steer("请改成简短回答")          // 注入 user 消息(运行中中途插话)
//	mb.Inject("用户 VIP 等级:钻石")     // 注入一次性上下文
//	mb.InjectPersistent("当前库存:低")   // 注入持久上下文(每步都带上)
//
// Inject/InjectPersistent 的内容以 <system-reminder> 包裹,放在**请求末尾**发送
// (末条是 user 消息时并入该条,否则追加一条 user 消息),不改 System、不写入对话历史。
// provider 的前缀缓存从请求头部匹配,放进 System 会让后面整段历史的缓存在内容变化时全部失效。
type Mailbox struct {
	ch   chan string // user 消息(原 Steer)
	mu   sync.Mutex
	once []string // 一次性 system 上下文
	keep []string // 持久 system 上下文
}

// NewMailbox 创建信箱。buf 控制 user 消息缓冲区大小;<=0 时用 8。
func NewMailbox(buf int) *Mailbox {
	if buf < 1 {
		buf = 8
	}
	return &Mailbox{ch: make(chan string, buf)}
}

// Steer 投入一条用户级中途插话(作为 user 消息注入对话)。
func (mb *Mailbox) Steer(msg string) bool {
	if mb == nil || msg == "" {
		return false
	}
	select {
	case mb.ch <- msg:
		return true
	default:
		return false
	}
}

// Inject 注入一次性上下文(仅随下一次模型调用发送,用后即弃)。
func (mb *Mailbox) Inject(content string) {
	if mb == nil || content == "" {
		return
	}
	mb.mu.Lock()
	defer mb.mu.Unlock()
	mb.once = append(mb.once, content)
}

// InjectPersistent 注入持久上下文(每次模型调用都发送,直到 ClearPersistent)。
func (mb *Mailbox) InjectPersistent(content string) {
	if mb == nil || content == "" {
		return
	}
	mb.mu.Lock()
	defer mb.mu.Unlock()
	mb.keep = append(mb.keep, content)
}

// ClearPersistent 清除所有持久注入。
func (mb *Mailbox) ClearPersistent() {
	if mb == nil {
		return
	}
	mb.mu.Lock()
	defer mb.mu.Unlock()
	mb.keep = nil
}

func (mb *Mailbox) drainSteer() []string {
	if mb == nil {
		return nil
	}
	var out []string
	for {
		select {
		case m := <-mb.ch:
			out = append(out, m)
		default:
			return out
		}
	}
}

func (mb *Mailbox) drainInject() string {
	if mb == nil {
		return ""
	}
	mb.mu.Lock()
	defer mb.mu.Unlock()

	total := len(mb.keep) + len(mb.once)
	if total == 0 {
		return ""
	}

	parts := make([]string, 0, total)
	parts = append(parts, mb.keep...)
	parts = append(parts, mb.once...)
	mb.once = nil

	var b []byte
	for i, p := range parts {
		if i > 0 {
			b = append(b, '\n')
		}
		b = append(b, p...)
	}
	return string(b)
}

// appendReminder 返回把 text 放到请求末尾后的请求副本,不改动入参的 Messages。
func appendReminder(req llm.Request, text string) llm.Request {
	if text == "" {
		return req
	}
	block := "<system-reminder>\n" + text + "\n</system-reminder>"
	msgs := make([]llm.Message, len(req.Messages), len(req.Messages)+1)
	copy(msgs, req.Messages)
	if n := len(msgs); n > 0 && msgs[n-1].Role == llm.User && msgs[n-1].ToolCallID == "" {
		last := cloneMessage(msgs[n-1])
		if len(last.Parts) > 0 {
			last.Parts = append(last.Parts, llm.Part{Type: llm.PartText, Text: block})
		} else {
			last.Content = joinSys(last.Content, block)
		}
		msgs[n-1] = last
	} else {
		msgs = append(msgs, llm.Message{Role: llm.User, Content: block, Source: llm.SourceMiddleware})
	}
	req.Messages = msgs
	return req
}

// Info 是一个 Agent 的元信息。
type Info struct {
	Name        string
	Description string
	Tools       []llm.ToolDef
}

// Agent 是可被统一编排的最小契约:Run/Continue 返回事件流。
type Agent interface {
	Run(ctx context.Context, req llm.Request, opts ...Option) iter.Seq2[Event, error]
	Continue(ctx context.Context, runID string, resolutions []Resolution, opts ...Option) iter.Seq2[Event, error]
	Info() Info
}

// ToolScope 在每步模型调用前过滤可用工具子集(per-agent scoping)。
type ToolScope interface {
	Filter(ctx context.Context, step int, tools []Tool) []Tool
}

// ToolScopeFunc 是 ToolScope 的函数适配器。
type ToolScopeFunc func(ctx context.Context, step int, tools []Tool) []Tool

func (f ToolScopeFunc) Filter(ctx context.Context, step int, tools []Tool) []Tool {
	return f(ctx, step, tools)
}

// Runner 驱动 agent 循环。PermitAsk 工具触发整轮原子暂停,经 Continue 决议后继续。
type Runner struct {
	Client   llm.Client
	Tools    []Tool
	MaxSteps int

	// MaxConsecutiveErrors 连续工具全失败轮数达到此值时熔断(默认 3)。
	// 防止工具持续报错时无意义消耗步数。
	MaxConsecutiveErrors int

	Name           string
	Description    string
	Planner        Planner
	ParallelTools  *bool // false 时整轮串行；nil 或 true 时仍遵守 Tool.SerialGroup
	Hooks          Hooks
	Mailbox        *Mailbox // 统一注入信箱(user 插话 + system 上下文)
	RepairToolArgs bool
	// ValidateToolArgs 在调用工具前用 Tool.Def.Parameters 校验参数(见 llm/schema 支持的子集)。
	// 校验失败不调用工具,把错误文本作为工具结果喂回模型。
	ValidateToolArgs bool
	// OutputSchema 非空时,终态文本必须是符合该 JSON Schema 的 JSON(允许外层 ```json 代码块)。
	// 不符合时把错误反馈给模型重新生成,最多 OutputRetries 次,之后 run 以 ErrOutputSchema 结束。
	OutputSchema json.RawMessage
	// OutputRetries 是输出不符合 OutputSchema 时的重试次数。零值为 2;负数表示不重试。
	OutputRetries int
	Compaction    compaction.Strategy
	// CompactionStallLimit 是压缩连续改动了上下文却没让它变小的允许次数,达到后 run 以
	// compaction.ErrCompactionStalled 结束。零值为 3。
	CompactionStallLimit int

	// Scope 在每步模型调用前过滤可用工具子集。nil 时使用全部 Tools。
	Scope ToolScope

	// Store 持久化暂停快照;nil 时用内置 MemoryRunStore(进程内)。
	Store RunStore
	// RunLeaseTTL 是多副本 Continue 的排他租约时长。Store 实现 RunCoordinator 时生效。
	// 零值为 30 秒；长时间工具调用期间 Runner 自动续约。
	RunLeaseTTL time.Duration

	// ---- 新增:双层中间件 + History/Context Provider ----

	// Middlewares 是 Agent 级中间件链。在 History/Context 注入之后、核心循环前后生效。
	// 与 llm.Client 装饰器(Provider 级)分层互补。
	Middlewares []AgentMiddleware

	// HistoryProv 在运行前加载历史消息,成功后持久化。nil 时不管理历史。
	HistoryProv HistoryProvider

	// ContextProvs 在运行前注入上下文消息和临时工具。nil 时不注入额外上下文。
	ContextProvs []ContextProvider

	// SessionID 用于 HistoryProvider 的 session 标识。空串时回退到 Name。
	SessionID string

	// ApprovalRules 持久化的 standing approval 规则。匹配的 PermitAsk 工具自动放行。
	// nil 时不启用(每次都要求审批)。
	ApprovalRules *ApprovalStore

	// sessionApprovals 只在显式标识的会话中生效。
	sessionApprovals sessionApprovalStore

	// toolGroups 在共享同一 Runner 的并发运行之间维护工具串行组。
	toolGroups toolSerialGroups

	// Policy 工具准入策略(Allow/Deny/Ask + Mode)。与 Tool.Permission 取更严者;
	// Ask 接到现有 HITL(Pause/Continue)。Deny 工具不会广告给模型。
	Policy *ToolPolicy

	// Recovery 模型调用失败时的同 run 恢复(prompt_too_long / max_output_tokens)。
	// nil 时用 DefaultRecovery。
	Recovery *Recovery

	// MissingToolResult 给历史里没有对应结果的工具调用生成补上的正文。
	// nil 时用固定说明。在每次模型调用前执行,避免厂商因悬空 tool_call 拒绝请求。
	MissingToolResult MissingToolResult

	// nestedResume 保存 AgentAsTool 等冒泡暂停时的子 Continue 回调(进程内,不入 Store)。
	nestedResume sync.Map // runID → func(ctx, []Resolution, ...Option) iter.Seq2[Event, error]

	// contextTools 保存本轮 ContextProvider 注入的工具(进程内,不入 Store)。
	// Continue 时挂回,保留闭包状态(如 RAG 引用编号);终态或删快照时清除。
	// 跨进程恢复时若没有缓存,会重新 Invoking 只取工具(不重复注入消息)。
	contextTools sync.Map // runID → []Tool

	// storeOnce 保护 Store 的懒初始化:同一个 *Runner 可被 BestOfN/Parallel 等并发复用,
	// 多个 goroutine 可能同时首次调用 Run/Continue,若不加同步会在 Store 字段上产生数据竞争。
	storeOnce sync.Once
}

// ensureStore 在首次 Run 时初始化默认 Store。并发安全(见 storeOnce 注释)。
func (r *Runner) ensureStore() {
	r.storeOnce.Do(func() {
		if r.Store == nil {
			r.Store = NewMemoryRunStore()
		}
	})
}

// Info 实现 Agent。
func (r *Runner) Info() Info {
	defs := make([]llm.ToolDef, len(r.Tools))
	for i, t := range r.Tools {
		defs[i] = t.Def
	}
	return Info{Name: r.Name, Description: r.Description, Tools: defs}
}

func (r *Runner) continueNested(ctx context.Context, runID string, snap *RunSnapshot, resolutions []Resolution) RunOutcome {
	v, ok := r.nestedResume.Load(runID)
	if !ok {
		return outcomeError(runID, nil, snap.Messages, fmt.Errorf("agent: nested resume lost for run %q (child=%s)", runID, snap.ChildRunID))
	}
	resume := v.(func(context.Context, []Resolution, ...Option) iter.Seq2[Event, error])
	childRes := filterResolutions(resolutions, snap.ChildSource)
	childOut := CollectOutcome(resume(ctx, childRes))
	switch childOut.Status {
	case StatusPaused:
		reqs := remapRequirements(childOut.Requirements, snap.ChildSource)
		snap.Requirements = reqs
		snap.ChildRunID = childOut.RunID
		if err := r.saveCheckpoint(ctx, runID, snap); err != nil {
			return outcomeError(runID, childOut.Response, snap.Messages, err)
		}
		return outcomePaused(runID, childOut.Response, snap.Messages, reqs)
	case StatusError:
		return outcomeError(runID, childOut.Response, snap.Messages, childOut.Err)
	case StatusDone:
		r.nestedResume.Delete(runID)
		msgs := cloneMessages(snap.Messages)
		toolName := strings.TrimPrefix(snap.ChildSource, "tool:")
		tcID := nestedToolCallID(msgs, toolName)
		content := ""
		if childOut.Response != nil {
			content = childOut.Response.Content
		}
		msgs = append(msgs, llm.Message{Role: llm.Tool, ToolCallID: tcID, Content: content})
		doneEv := checkpoint.NewEvent(checkpoint.TypeAgentCompleted, runID)
		doneEv.ChildRunID = snap.ChildRunID
		doneEv.Source = snap.ChildSource
		doneEv.Result = content
		r.appendCheckpoint(ctx, runID, doneEv)
		_ = r.Store.Delete(ctx, runID)
		req := snap.Request
		maxSteps := r.MaxSteps
		if maxSteps <= 0 {
			maxSteps = DefaultMaxSteps
		}
		return r.runLoop(ctx, runID, req, msgs, snap.Step+1, nil, r.Tools, maxSteps)
	default:
		return outcomeError(runID, childOut.Response, snap.Messages, fmt.Errorf("agent: unexpected child status %q", childOut.Status))
	}
}

func filterResolutions(resolutions []Resolution, _ string) []Resolution {
	// 顶层暴露的 Requirement.ID 未改;Source 仅作标注。全部转交子 Continue。
	return resolutions
}

func nestedToolCallID(msgs []llm.Message, toolName string) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != llm.Assistant {
			continue
		}
		for _, tc := range msgs[i].ToolCalls {
			if tc.Name == toolName {
				return tc.ID
			}
		}
	}
	return ""
}

func (r *Runner) afterTurn(ctx context.Context, out *RunOutcome) {
	if r.Hooks.AfterTurn != nil {
		r.Hooks.AfterTurn(ctx, out)
	}
}

func (r *Runner) pauseNested(ctx context.Context, runID string, req llm.Request, msgs []llm.Message, resp *llm.Response, step int, np *NestedPauseError) RunOutcome {
	reqs := remapRequirements(np.Child.Requirements, np.Source)
	snap := &RunSnapshot{
		Kind:         "runner",
		Request:      req,
		Messages:     cloneMessages(msgs),
		Step:         step,
		ChildRunID:   np.Child.RunID,
		ChildSource:  np.Source,
		Requirements: reqs,
	}
	if np.Resume != nil {
		r.nestedResume.Store(runID, np.Resume)
	}
	spawnEv := checkpoint.NewEvent(checkpoint.TypeAgentSpawned, runID).WithStep(step)
	spawnEv.ChildRunID = np.Child.RunID
	spawnEv.Source = np.Source
	r.appendCheckpoint(ctx, runID, spawnEv)
	if err := r.saveCheckpoint(ctx, runID, snap); err != nil {
		return outcomeError(runID, resp, msgs, err)
	}
	out := outcomePaused(runID, resp, msgs, reqs)
	out.step = step
	return out
}

func remapRequirements(reqs []Requirement, source string) []Requirement {
	out := make([]Requirement, len(reqs))
	for i, rq := range reqs {
		out[i] = rq
		if rq.Source == "" {
			out[i].Source = source
		} else {
			out[i].Source = source + "/" + rq.Source
		}
	}
	return out
}

func (r *Runner) askRequirements(ctx context.Context, byName map[string]Tool, tcs []llm.ToolCall) []Requirement {
	var reqs []Requirement
	for i, tc := range tcs {
		t, ok := byName[tc.Name]
		perm := PermitAllow
		if ok {
			perm = r.effectivePerm(t, tc)
		} else if r.Policy != nil {
			perm = r.Policy.Decide(tc)
		}
		if perm == PermitAsk {
			if r.approved(ctx, t, tc) {
				continue
			}
			id := tc.ID
			if id == "" {
				id = fmt.Sprintf("ask-%d", i)
			}
			tc.Arguments = slices.Clone(tc.Arguments)
			rq := Requirement{ID: id, ToolCall: tc}
			if t.ApprovalPreview != nil {
				preview, err := t.ApprovalPreview(ctx, tc.Arguments)
				if err != nil {
					rq.PreviewError = err.Error()
				} else {
					rq.Preview = preview
				}
			}
			reqs = append(reqs, rq)
		}
	}
	return reqs
}

type toolOutcome struct {
	tc     llm.ToolCall
	result string
	fatal  error
}

func (r *Runner) parallelEnabled(n int) bool {
	if n <= 1 {
		return false
	}
	if r.ParallelTools != nil {
		return *r.ParallelTools
	}
	return true
}

func (r *Runner) runTools(ctx context.Context, step int, byName map[string]Tool, tcs []llm.ToolCall, emit func(Event)) ([]llm.Message, error, *NestedPauseError) {
	return r.execToolCalls(ctx, step, byName, tcs, nil, nil, emit)
}

// execPending 在 Continue 时执行整轮 pending:Ask 用 resolutions,其余走正常 dispatch。
func (r *Runner) execPending(ctx context.Context, step int, byName map[string]Tool, tcs []llm.ToolCall, reqs []Requirement, byRes map[string]Resolution, emit func(Event)) ([]llm.Message, error, *NestedPauseError) {
	ask := map[string]Requirement{}
	for _, rq := range reqs {
		ask[rq.ID] = rq
	}
	return r.execToolCalls(ctx, step, byName, tcs, ask, byRes, emit)
}

func (r *Runner) execToolCalls(ctx context.Context, step int, byName map[string]Tool, tcs []llm.ToolCall, ask map[string]Requirement, byRes map[string]Resolution, emit func(Event)) ([]llm.Message, error, *NestedPauseError) {
	if !r.parallelEnabled(len(tcs)) {
		var msgs []llm.Message
		for i, tc := range tcs {
			if err := ctx.Err(); err != nil {
				return msgs, err, nil
			}
			out := r.execOne(ctx, step, byName, tc, ask, byRes, i, emit)
			if out.fatal != nil {
				var np *NestedPauseError
				if errors.As(out.fatal, &np) {
					return msgs, nil, np
				}
				return msgs, out.fatal, nil
			}
			msgs = append(msgs, llm.Message{Role: llm.Tool, ToolCallID: tc.ID, Content: out.result})
		}
		return msgs, nil, nil
	}

	outs := make([]*toolOutcome, len(tcs))
	emitTool := emit
	if emit != nil {
		var emitMu sync.Mutex
		emitTool = func(e Event) {
			emitMu.Lock()
			defer emitMu.Unlock()
			emit(e)
		}
	}
	var wg sync.WaitGroup
	for _, indices := range toolLanes(byName, tcs) {
		wg.Go(func() {
			for _, i := range indices {
				tc := tcs[i]
				if err := ctx.Err(); err != nil {
					outs[i] = &toolOutcome{tc: tc, fatal: err}
					return
				}
				out := r.execOne(ctx, step, byName, tc, ask, byRes, i, emitTool)
				outs[i] = &out
				if out.fatal != nil {
					return
				}
			}
		})
	}
	wg.Wait()

	msgs := make([]llm.Message, 0, len(tcs))
	var nested *NestedPauseError
	for i, out := range outs {
		if out == nil {
			continue
		}
		if out.fatal != nil {
			var np *NestedPauseError
			if errors.As(out.fatal, &np) {
				if nested == nil {
					nested = np
				}
				continue
			}
			return msgs, out.fatal, nil
		}
		msgs = append(msgs, llm.Message{Role: llm.Tool, ToolCallID: tcs[i].ID, Content: out.result})
	}
	if nested != nil {
		return msgs, nil, nested
	}
	return msgs, nil, nil
}

func (r *Runner) execOne(ctx context.Context, step int, byName map[string]Tool, tc llm.ToolCall, ask map[string]Requirement, byRes map[string]Resolution, idx int, emit func(Event)) toolOutcome {
	// BeforeTool: 动态 gate + 参数改写(waterfall)。
	if r.Hooks.BeforeTool != nil {
		originalID := tc.ID
		id := originalID
		if id == "" {
			id = fmt.Sprintf("ask-%d", idx)
		}
		tc.Arguments = slices.Clone(tc.Arguments)
		perm, err := r.Hooks.BeforeTool(ctx, step, &tc)
		if err != nil {
			return toolOutcome{tc: tc, fatal: err}
		}
		if _, pending := ask[id]; pending && tc.ID != originalID {
			return toolOutcome{tc: tc, fatal: errors.New("agent: tool call ID changed after approval")}
		}
		switch perm {
		case PermitDeny:
			result := fmt.Sprintf("工具 %q 被策略拒绝(deny)", tc.Name)
			if emit != nil {
				emit(Event{Type: EventToolResult, Step: step, ToolCall: &tc, Result: result})
			}
			return toolOutcome{tc: tc, result: result}
		case PermitAsk:
			result := fmt.Sprintf("工具 %q 需要审批(ask)", tc.Name)
			return toolOutcome{tc: tc, result: result}
		}
	}
	if group := byName[tc.Name].SerialGroup; group != "" {
		release, err := r.toolGroups.acquire(ctx, group)
		if err != nil {
			return toolOutcome{tc: tc, fatal: err}
		}
		defer release()
	}
	if emit != nil {
		tc := tc
		emit(Event{Type: EventToolStart, Step: step, ToolCall: &tc})
	}
	if err := ctx.Err(); err != nil {
		return toolOutcome{tc: tc, fatal: err}
	}
	result, fatal := r.dispatch(ctx, byName, tc, ask, byRes, idx)
	if fatal != nil {
		return toolOutcome{tc: tc, result: result, fatal: fatal}
	}
	if emit != nil {
		tc := tc
		emit(Event{Type: EventToolResult, Step: step, ToolCall: &tc, Result: result})
	}
	// AfterTool: 可改写 result(waterfall)。
	if r.Hooks.AfterTool != nil {
		if err := r.Hooks.AfterTool(ctx, step, tc, &result); err != nil {
			return toolOutcome{tc: tc, result: result, fatal: err}
		}
	}
	return toolOutcome{tc: tc, result: result}
}

func (r *Runner) effectivePerm(t Tool, tc llm.ToolCall) Permission {
	perm := t.Permission
	if t.CallPermission != nil {
		perm = t.CallPermission(tc.Arguments)
	}
	if r.Policy != nil {
		perm = stricterPerm(perm, r.Policy.Decide(tc))
	}
	return perm
}

func (r *Runner) dispatch(ctx context.Context, byName map[string]Tool, tc llm.ToolCall, ask map[string]Requirement, byRes map[string]Resolution, idx int) (result string, fatal error) {
	t, ok := byName[tc.Name]
	if !ok {
		return fmt.Sprintf("error: unknown tool %q", tc.Name), nil
	}
	perm := r.effectivePerm(t, tc)
	if perm == PermitDeny {
		return fmt.Sprintf("工具 %q 被策略拒绝(deny),不可调用", tc.Name), nil
	}
	id := tc.ID
	if id == "" {
		id = fmt.Sprintf("ask-%d", idx)
	}
	var grant *sessionGrant
	if rq, pending := ask[id]; pending {
		res, ok := byRes[id]
		if !ok {
			return "", fmt.Errorf("agent: missing resolution for %q", id)
		}
		if !res.Approved {
			msg := fmt.Sprintf("工具 %q 的调用被拒绝", tc.Name)
			if res.Reason != "" {
				msg += ": " + res.Reason
			}
			return msg, nil
		}
		if rq.ToolCall.Name != tc.Name || !sameArguments(rq.ToolCall.Arguments, tc.Arguments) {
			return "error: tool call changed after approval", nil
		}
		if t.ApprovalPreview != nil {
			preview, err := t.ApprovalPreview(ctx, tc.Arguments)
			if err != nil {
				return "error: " + err.Error(), nil
			}
			if rq.PreviewError != "" || rq.Preview != preview {
				return "error: approval preview changed; request a new approval", nil
			}
		} else if rq.Preview != "" || rq.PreviewError != "" {
			return "error: tool approval preview is unavailable", nil
		}
		if res.ForSession || len(res.CommandPrefix) > 0 {
			var err error
			grant, err = r.newSessionGrant(ctx, t, tc, res)
			if err != nil {
				return "error: " + err.Error(), nil
			}
		}
	} else if perm == PermitAsk && !r.approved(ctx, t, tc) {
		return fmt.Sprintf("工具 %q 需要审批但未提供决议", tc.Name), nil
	}
	args := tc.Arguments
	if r.RepairToolArgs && len(args) > 0 && !json.Valid(args) {
		if fixed, ok := RepairJSON(args); ok {
			args = fixed
		}
	}
	if r.ValidateToolArgs && len(t.Def.Parameters) > 0 {
		if len(args) == 0 {
			args = json.RawMessage(`{}`)
		}
		// 校验失败作为工具结果返回,模型可据此改参数重试(与工具报错的处理一致)。
		if err := schema.Validate(t.Def.Parameters, args); err != nil {
			return "error: invalid arguments for " + tc.Name + ": " + err.Error(), nil
		}
	}
	out, err := t.Call(ctx, args)
	if err != nil {
		var np *NestedPauseError
		if errors.As(err, &np) {
			return "", np
		}
		var detail *ToolError
		if errors.As(err, &detail) && detail != nil {
			data, _ := json.Marshal(detail)
			return "error: " + string(data), nil
		}
		return "error: " + err.Error(), nil
	}
	if grant != nil {
		r.sessionApprovals.add(grant)
	}
	return out, nil
}

// Bool 返回 *bool,便于设置 ParallelTools。
func Bool(v bool) *bool { return &v }
