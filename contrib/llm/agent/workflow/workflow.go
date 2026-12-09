// Package workflow 提供声明式图编排引擎,用于构建复杂 agent 工作流。
//
// 与 Chain/Team/Parallel 代码级组合互补:图引擎适合条件分支、循环审批、动态路由等
// 用代码组合难以表达的复杂编排。简单场景仍推荐 Chain/Team/Parallel。
//
// 核心概念:
//   - Node: 图中的一个执行节点(agent 调用、工具调用、条件判断、HITL 审批等)
//   - Edge: 节点间的连接(直连、条件、扇出/扇入)
//   - Workflow: 不可变图定义(由 Builder 构建)
//   - Engine: 执行器,驱动图的运行并管理状态
//   - FailurePolicy: 节点失败后原地重试、打回返工(ReworkTo)与执行轮数上限(MaxVisits)
//   - Fingerprint: 图定义指纹,Checkpoint 记录它,Resume 时定义已变则拒绝
//
// 设计原则:图定义与执行分离;节点行为通过 NodeFunc 注入,引擎不关心具体逻辑。
package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"sync"
	"sync/atomic"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
)

// NodeID 是节点的唯一标识。
type NodeID string

// Reserved node IDs.
const (
	StartNode NodeID = "__start__"
	EndNode   NodeID = "__end__"
)

// NodeFunc 定义节点的执行逻辑。接收当前状态,返回输出和下一步路由键。
// routeKey 用于条件边的匹配;空串表示走默认边。
type NodeFunc func(ctx context.Context, state *State) (routeKey string, err error)

// Node 是图中的一个节点。
type Node struct {
	ID      NodeID
	Func    NodeFunc
	Policy  FailurePolicy // 失败后的重试/返工策略
	Version string        // 参与 Workflow.Fingerprint,见 WithVersion
}

// EdgeType 标识边的类型。
type EdgeType int

const (
	EdgeDirect      EdgeType = iota // 无条件直连
	EdgeConditional                 // 条件路由(基于 routeKey)
	EdgeFanOut                      // 扇出(并发执行多个目标)
	EdgeFanIn                       // 扇入屏障(等待所有源完成)
)

// Edge 连接两个节点。
type Edge struct {
	From     NodeID
	To       NodeID
	Type     EdgeType
	RouteMap map[string]NodeID // EdgeConditional: routeKey → target
	FanOut   []NodeID          // EdgeFanOut: 并发目标
}

// Checkpoint 是工作流执行的检查点,在每个节点成功后(或停在人工关口时)产生。
// State 是产生时刻的快照,之后的执行不会改动它;整个 Checkpoint 可 JSON 编码后持久化,
// 在任意进程交给 Engine.Resume 继续执行。
type Checkpoint struct {
	RunID       string          `json:"run_id"`
	WorkflowID  string          `json:"workflow_id"`
	Fingerprint string          `json:"fingerprint"` // 产生检查点时的 Workflow.Fingerprint,Resume 时校验
	CurrentNode NodeID          `json:"current_node"`
	RouteKey    string          `json:"route_key,omitempty"` // CurrentNode 返回的路由键,Resume 时据此选下一节点
	Interrupt   *Interrupt      `json:"interrupt,omitempty"` // 非 nil:停在 CurrentNode 等待答复,Resume 时重新执行该节点
	State       *State          `json:"state"`
	Completed   map[NodeID]bool `json:"completed,omitempty"`
	Visits      map[NodeID]int  `json:"visits,omitempty"` // 各节点已执行轮数,Resume 后继续计入 MaxVisits
	StepCount   int             `json:"step_count"`
}

// State 是工作流执行过程中的可变状态容器。
// values、msgs、output 各自持有独立锁以降低并发竞争。
type State struct {
	valMu  sync.RWMutex
	values map[string]any

	msgMu  sync.RWMutex
	msgs   []llm.Message
	msgVer atomic.Uint64 // COW 版本号,每次 AppendMessage 递增

	outMu  sync.RWMutex
	output *llm.Response

	failMu  sync.RWMutex
	failure *Failure

	ansMu   sync.RWMutex
	answers map[NodeID]Answer // 人工关口的答复,见 Await
}

// NewState 创建空状态。
func NewState() *State {
	return &State{values: make(map[string]any)}
}

// Set 设置键值对。
func (s *State) Set(key string, value any) {
	s.valMu.Lock()
	defer s.valMu.Unlock()
	s.values[key] = value
}

func (s *State) del(key string) {
	s.valMu.Lock()
	defer s.valMu.Unlock()
	delete(s.values, key)
}

// Get 获取值。
func (s *State) Get(key string) (any, bool) {
	s.valMu.RLock()
	defer s.valMu.RUnlock()
	v, ok := s.values[key]
	return v, ok
}

// GetTyped 类型安全的值获取。从 JSON 恢复的 State(见 UnmarshalJSON)中值以
// json.RawMessage 保存,首次读取时解码为 T 并缓存。
func GetTyped[T any](s *State, key string) (T, bool) {
	var zero T
	v, ok := s.Get(key)
	if !ok {
		return zero, false
	}
	if t, ok := v.(T); ok {
		return t, true
	}
	raw, ok := v.(json.RawMessage)
	if !ok {
		return zero, false
	}
	var t T
	if err := json.Unmarshal(raw, &t); err != nil {
		return zero, false
	}
	s.Set(key, t)
	return t, true
}

// Messages 返回当前消息列表的快照。
// 底层使用 COW:只在 msgs 被修改过后才做一次拷贝,连续读取返回同一份快照。
func (s *State) Messages() []llm.Message {
	s.msgMu.RLock()
	defer s.msgMu.RUnlock()
	return append([]llm.Message(nil), s.msgs...)
}

// AppendMessage 追加消息。
func (s *State) AppendMessage(m llm.Message) {
	s.msgMu.Lock()
	defer s.msgMu.Unlock()
	s.msgs = append(s.msgs, m)
	s.msgVer.Add(1)
}

// MessagesLen 返回当前消息数量(不拷贝)。
func (s *State) MessagesLen() int {
	s.msgMu.RLock()
	defer s.msgMu.RUnlock()
	return len(s.msgs)
}

// SetOutput 设置最终输出。
func (s *State) SetOutput(r *llm.Response) {
	s.outMu.Lock()
	defer s.outMu.Unlock()
	s.output = r
}

// Output 返回最终输出。
func (s *State) Output() *llm.Response {
	s.outMu.RLock()
	defer s.outMu.RUnlock()
	return s.output
}

// Workflow 是不可变的图定义。
type Workflow struct {
	ID          string
	nodes       map[NodeID]*Node
	edges       map[NodeID][]Edge
	fingerprint string
}

// Fingerprint 返回图定义指纹:覆盖节点 ID、版本、失败策略与全部边。
// 运行中的 Checkpoint 记录它,定义变化后旧 Checkpoint 不能 Resume,
// 避免同一次执行前后跑在两套流程上。
func (w *Workflow) Fingerprint() string { return w.fingerprint }

// Builder 用于流畅地构建 Workflow。
type Builder struct {
	id     string
	nodes  map[NodeID]*Node
	edges  map[NodeID][]Edge
	errors []error
}

// NewBuilder 创建工作流构建器。
func NewBuilder(id string) *Builder {
	return &Builder{
		id:    id,
		nodes: make(map[NodeID]*Node),
		edges: make(map[NodeID][]Edge),
	}
}

// AddNode 添加节点。opts 配置失败策略(WithRetry/WithReworkTo/WithMaxVisits)与版本。
func (b *Builder) AddNode(id NodeID, fn NodeFunc, opts ...NodeOption) *Builder {
	if id == StartNode || id == EndNode {
		b.errors = append(b.errors, fmt.Errorf("workflow: cannot add reserved node %q", id))
		return b
	}
	if _, exists := b.nodes[id]; exists {
		b.errors = append(b.errors, fmt.Errorf("workflow: duplicate node %q", id))
		return b
	}
	n := &Node{ID: id, Func: fn}
	for _, o := range opts {
		o(n)
	}
	b.nodes[id] = n
	return b
}

// AddEdge 添加无条件直连边。
func (b *Builder) AddEdge(from, to NodeID) *Builder {
	b.edges[from] = append(b.edges[from], Edge{From: from, To: to, Type: EdgeDirect})
	return b
}

// AddConditionalEdge 添加条件边:from 节点的 routeKey 匹配 routeMap 中的 key。
// defaultTarget 是无匹配时的默认目标(空则报错)。
func (b *Builder) AddConditionalEdge(from NodeID, routeMap map[string]NodeID, defaultTarget NodeID) *Builder {
	if defaultTarget != "" {
		routeMap[""] = defaultTarget
	}
	b.edges[from] = append(b.edges[from], Edge{
		From:     from,
		To:       defaultTarget,
		Type:     EdgeConditional,
		RouteMap: routeMap,
	})
	return b
}

// AddFanOut 添加扇出边:from 完成后并发执行所有 targets。
func (b *Builder) AddFanOut(from NodeID, targets ...NodeID) *Builder {
	b.edges[from] = append(b.edges[from], Edge{
		From:   from,
		Type:   EdgeFanOut,
		FanOut: targets,
	})
	return b
}

// AddFanIn 添加扇入屏障边:等待所有 sources 完成后执行 target。
func (b *Builder) AddFanIn(sources []NodeID, target NodeID) *Builder {
	for _, src := range sources {
		b.edges[src] = append(b.edges[src], Edge{
			From: src,
			To:   target,
			Type: EdgeFanIn,
		})
	}
	return b
}

// SetEntryPoint 设置起始节点(从 __start__ 到 target)。
func (b *Builder) SetEntryPoint(target NodeID) *Builder {
	return b.AddEdge(StartNode, target)
}

// SetFinishPoint 设置结束节点(从 source 到 __end__)。
func (b *Builder) SetFinishPoint(source NodeID) *Builder {
	return b.AddEdge(source, EndNode)
}

// isReservedOrNode 检查 id 是保留节点或已注册的用户节点。
func (b *Builder) isReservedOrNode(id NodeID) bool {
	if id == StartNode || id == EndNode {
		return true
	}
	_, ok := b.nodes[id]
	return ok
}

// Build 构建不可变的 Workflow。有错误时返回 nil + error。
// 校验内容:累积错误、入口点、边目标节点存在性、同一节点不能有多条路由边(Direct/Conditional/FanOut)。
func (b *Builder) Build() (*Workflow, error) {
	if len(b.errors) > 0 {
		return nil, fmt.Errorf("workflow: build errors: %v", b.errors)
	}
	if _, ok := b.edges[StartNode]; !ok {
		return nil, fmt.Errorf("workflow: no entry point (use SetEntryPoint)")
	}

	// 校验边引用的目标节点都存在
	for from, edgeList := range b.edges {
		routeEdges := 0
		for _, edge := range edgeList {
			switch edge.Type {
			case EdgeDirect:
				if !b.isReservedOrNode(edge.To) && from != StartNode {
					b.errors = append(b.errors, fmt.Errorf("workflow: edge from %q to unknown node %q", from, edge.To))
				}
				if edge.To != EndNode {
					routeEdges++
				}
			case EdgeConditional:
				routeEdges++
				for key, target := range edge.RouteMap {
					if !b.isReservedOrNode(target) {
						b.errors = append(b.errors, fmt.Errorf("workflow: conditional edge from %q, key %q to unknown node %q", from, key, target))
					}
				}
			case EdgeFanOut:
				routeEdges++
				for _, target := range edge.FanOut {
					if !b.isReservedOrNode(target) {
						b.errors = append(b.errors, fmt.Errorf("workflow: fan-out from %q to unknown node %q", from, target))
					}
				}
			case EdgeFanIn:
				if !b.isReservedOrNode(edge.To) {
					b.errors = append(b.errors, fmt.Errorf("workflow: fan-in from %q to unknown node %q", from, edge.To))
				}
			}
		}
		if routeEdges > 1 {
			b.errors = append(b.errors, fmt.Errorf("workflow: node %q has %d routing edges (Direct/Conditional/FanOut); at most 1 allowed", from, routeEdges))
		}
	}

	fanOutTargets := map[NodeID]bool{}
	for _, edgeList := range b.edges {
		for _, edge := range edgeList {
			if edge.Type == EdgeFanOut {
				for _, t := range edge.FanOut {
					fanOutTargets[t] = true
				}
			}
		}
	}
	for id, n := range b.nodes {
		p := n.Policy
		if p.Retries < 0 || p.MaxVisits < 0 || p.Backoff < 0 {
			b.errors = append(b.errors, fmt.Errorf("workflow: node %q has negative failure policy value", id))
		}
		if p.ReworkTo == "" {
			continue
		}
		if _, ok := b.nodes[p.ReworkTo]; !ok {
			b.errors = append(b.errors, fmt.Errorf("workflow: node %q reworks to unknown node %q", id, p.ReworkTo))
		}
		if fanOutTargets[id] {
			b.errors = append(b.errors, fmt.Errorf("workflow: fan-out branch %q cannot rework (use WithRetry)", id))
		}
	}

	if len(b.errors) > 0 {
		return nil, fmt.Errorf("workflow: build errors: %v", b.errors)
	}

	return &Workflow{
		ID:          b.id,
		nodes:       b.nodes,
		edges:       b.edges,
		fingerprint: fingerprint(b.id, b.nodes, b.edges),
	}, nil
}

// Engine 驱动 Workflow 的执行。
type Engine struct {
	workflow     *Workflow
	maxSteps     int
	maxFanOut    int // 扇出并发度上限,<=0 不限制
	onStep       func(step int, nodeID NodeID)
	checkpointFn func(ctx context.Context, cp *Checkpoint) error
	store        CheckpointStore
	autoDelete   bool // 成功结束时 DeleteCheckpoints
	traceFn      func(ctx context.Context, t NodeTrace)
	tracer       agent.Tracer
}

// EngineOption 配置 Engine。
type EngineOption func(*Engine)

// WithMaxSteps 设置最大执行步数(防止无限循环)。
func WithMaxSteps(n int) EngineOption {
	return func(e *Engine) { e.maxSteps = n }
}

// WithMaxFanOut 限制扇出节点的最大并发数。n<=0 不限制。
func WithMaxFanOut(n int) EngineOption {
	return func(e *Engine) { e.maxFanOut = n }
}

// WithOnStep 设置步骤回调。
func WithOnStep(fn func(step int, nodeID NodeID)) EngineOption {
	return func(e *Engine) { e.onStep = fn }
}

// WithCheckpointFunc 设置检查点回调(每个节点成功后、停在人工关口时调用)。
// 回调拿到的 Checkpoint 是独立快照,可直接保存或 JSON 编码持久化。
func WithCheckpointFunc(fn func(ctx context.Context, cp *Checkpoint) error) EngineOption {
	return func(e *Engine) { e.checkpointFn = fn }
}

// WithCheckpointStore 把每个检查点(与 WithCheckpointFunc 同一时机)追加保存到 store,
// 之后可用 ResumeRun 按 runID 恢复,或 ListCheckpoints 取任意历史检查点交给 Resume 重跑。
// 保存失败会终止本次执行。
func WithCheckpointStore(s CheckpointStore) EngineOption {
	return func(e *Engine) { e.store = s }
}

// WithAutoDeleteCheckpoints 在工作流成功跑完(产出 Final)后删除该 run 的全部检查点。
// 停在人工关口、失败或超步数时不删,便于排查与 Resume。需要 WithCheckpointStore。
func WithAutoDeleteCheckpoints() EngineOption {
	return func(e *Engine) { e.autoDelete = true }
}

// RunOption 配置一次 Run。
type RunOption func(*runConfig)

type runConfig struct {
	runID string
}

// WithRunID 指定本次执行的 runID(默认随机生成),用于和业务单号对应。
func WithRunID(id string) RunOption {
	return func(c *runConfig) { c.runID = id }
}

// NewEngine 创建执行引擎。
func NewEngine(wf *Workflow, opts ...EngineOption) *Engine {
	e := &Engine{workflow: wf, maxSteps: 100}
	for _, o := range opts {
		o(e)
	}
	return e
}

// Run 同步执行工作流,返回最终输出。
func (e *Engine) Run(ctx context.Context, req llm.Request, opts ...RunOption) (*llm.Response, error) {
	return collect(e.RunIter(ctx, req, opts...))
}

// collect 消费事件流;停在人工关口时返回 *InterruptError(含 Checkpoint)。
func collect(seq iter.Seq2[agent.Event, error]) (*llm.Response, error) {
	var result *llm.Response
	for ev, err := range seq {
		if err != nil {
			return nil, err
		}
		switch ev.Type {
		case agent.EventFinal:
			result = ev.Response
		case agent.EventPaused:
			return nil, ev.Err
		}
	}
	return result, nil
}

// RunIter 迭代器模式执行工作流,逐步产出事件;每个事件的 RunID 为本次执行的 runID。
func (e *Engine) RunIter(ctx context.Context, req llm.Request, opts ...RunOption) iter.Seq2[agent.Event, error] {
	return func(yield func(agent.Event, error) bool) {
		var cfg runConfig
		for _, o := range opts {
			o(&cfg)
		}
		if cfg.runID == "" {
			cfg.runID = newRunID()
		}
		yield = withRunID(cfg.runID, yield)
		state := NewState()
		for _, m := range req.Messages {
			state.AppendMessage(m)
		}
		state.Set("system", req.System)
		state.Set("model", req.Model)

		current := e.resolveStart()
		if current == "" {
			yield(agent.Event{}, fmt.Errorf("workflow: cannot resolve entry point"))
			return
		}
		e.loop(ctx, &run{id: cfg.runID, state: state, completed: map[NodeID]bool{}, visits: map[NodeID]int{}}, current, yield)
	}
}

// ResumeRun 从 WithCheckpointStore 中 runID 的最新检查点继续执行,见 ResumeRunIter。
func (e *Engine) ResumeRun(ctx context.Context, runID string, opts ...ResumeOption) (*llm.Response, error) {
	return collect(e.ResumeRunIter(ctx, runID, opts...))
}

// ResumeRunIter 从 WithCheckpointStore 中 runID 的最新检查点继续执行。
// 没有配置存储时报错;run 没有检查点时返回 ErrNoCheckpoint。
func (e *Engine) ResumeRunIter(ctx context.Context, runID string, opts ...ResumeOption) iter.Seq2[agent.Event, error] {
	return func(yield func(agent.Event, error) bool) {
		if e.store == nil {
			yield(agent.Event{RunID: runID}, errors.New("workflow: ResumeRun requires WithCheckpointStore"))
			return
		}
		cp, err := e.store.LatestCheckpoint(ctx, runID)
		if err != nil {
			yield(agent.Event{RunID: runID}, fmt.Errorf("workflow: load checkpoint of run %q: %w", runID, err))
			return
		}
		if cp.RunID == "" {
			cp.RunID = runID
		}
		for ev, err := range e.ResumeIter(ctx, cp, opts...) {
			if !yield(ev, err) {
				return
			}
		}
	}
}

func withRunID(runID string, yield func(agent.Event, error) bool) func(agent.Event, error) bool {
	return func(ev agent.Event, err error) bool {
		ev.RunID = runID
		return yield(ev, err)
	}
}

// Resume 从检查点同步继续执行,返回最终输出;再次停在人工关口时返回 *InterruptError。
func (e *Engine) Resume(ctx context.Context, cp *Checkpoint, opts ...ResumeOption) (*llm.Response, error) {
	return collect(e.ResumeIter(ctx, cp, opts...))
}

// ResumeIter 从检查点继续执行,cp 本身不会被修改,可重复使用。
//   - 普通检查点:按 cp.RouteKey 路由到 cp.CurrentNode 的下一节点;
//   - 人工关口检查点(cp.Interrupt 非 nil):必须用 WithAnswer 提供答复,
//     关口节点重新执行,其中的 Await 返回该答复。
//
// 步数与各节点执行轮数沿用检查点中的值。图定义指纹不一致时返回 ErrDefinitionChanged。
func (e *Engine) ResumeIter(ctx context.Context, cp *Checkpoint, opts ...ResumeOption) iter.Seq2[agent.Event, error] {
	return func(yield func(agent.Event, error) bool) {
		if cp == nil || cp.State == nil {
			yield(agent.Event{}, fmt.Errorf("workflow: resume requires checkpoint with state"))
			return
		}
		if cp.Fingerprint != e.workflow.fingerprint {
			yield(agent.Event{}, fmt.Errorf("%w: workflow %q", ErrDefinitionChanged, e.workflow.ID))
			return
		}
		var cfg resumeConfig
		for _, o := range opts {
			o(&cfg)
		}
		runID := cp.RunID
		if runID == "" {
			runID = newRunID()
		}
		yield = withRunID(runID, yield)
		r := &run{id: runID, state: cp.State.Snapshot(), completed: maps.Clone(cp.Completed), visits: maps.Clone(cp.Visits), step: cp.StepCount}
		if r.completed == nil {
			r.completed = map[NodeID]bool{}
		}
		if r.visits == nil {
			r.visits = map[NodeID]int{}
		}
		if cp.Interrupt != nil {
			if cfg.answer == nil {
				yield(agent.Event{}, fmt.Errorf("%w: node %q", ErrAnswerRequired, cp.Interrupt.Node))
				return
			}
			r.state.setAnswer(cp.Interrupt.Node, *cfg.answer)
			e.loop(ctx, r, cp.Interrupt.Node, yield)
			return
		}
		ctx = context.WithValue(ctx, runKey{}, runID)
		next, err := e.resolveNext(ctx, cp.CurrentNode, cp.RouteKey, r.state, &r.step, yield)
		if err != nil {
			yield(agent.Event{}, err)
			return
		}
		e.loop(ctx, r, next, yield)
	}
}

func (e *Engine) checkpoint(r *run, current NodeID, routeKey string, it *Interrupt) *Checkpoint {
	return &Checkpoint{
		RunID:       r.id,
		WorkflowID:  e.workflow.ID,
		Fingerprint: e.workflow.fingerprint,
		CurrentNode: current,
		RouteKey:    routeKey,
		Interrupt:   it,
		State:       r.state.Snapshot(),
		Completed:   maps.Clone(r.completed),
		Visits:      maps.Clone(r.visits),
		StepCount:   r.step,
	}
}

// run 是一次执行的可变进度。
type run struct {
	id        string
	state     *State
	completed map[NodeID]bool
	visits    map[NodeID]int
	step      int
}

// persist 把检查点交给回调与存储。
func (e *Engine) persist(ctx context.Context, cp *Checkpoint) error {
	if e.checkpointFn != nil {
		if err := e.checkpointFn(ctx, cp); err != nil {
			return fmt.Errorf("workflow: checkpoint: %w", err)
		}
	}
	if e.store != nil {
		if err := e.store.SaveCheckpoint(ctx, cp.RunID, cp); err != nil {
			return fmt.Errorf("workflow: save checkpoint: %w", err)
		}
	}
	return nil
}

func (e *Engine) loop(ctx context.Context, r *run, current NodeID, yield func(agent.Event, error) bool) {
	ctx = context.WithValue(ctx, runKey{}, r.id)
	for current != EndNode && r.step < e.maxSteps {
		if err := ctx.Err(); err != nil {
			yield(agent.Event{}, err)
			return
		}

		node, ok := e.workflow.nodes[current]
		if !ok {
			yield(agent.Event{}, fmt.Errorf("workflow: unknown node %q", current))
			return
		}
		r.visits[current]++
		if limit := node.Policy.MaxVisits; limit > 0 && r.visits[current] > limit {
			yield(agent.Event{}, fmt.Errorf("%w: node %q ran %d times (max %d)", ErrVisitLimit, current, r.visits[current]-1, limit))
			return
		}
		r.step++

		if e.onStep != nil {
			e.onStep(r.step, current)
		}

		routeKey, err := e.callNode(ctx, node, r.state, r.step, false)
		if ie, ok := errors.AsType[*InterruptError](err); ok {
			// 暂停不计入步数与执行轮数:Resume 时该节点重新执行一次。
			r.step--
			r.visits[current]--
			cp := e.checkpoint(r, current, "", &ie.Interrupt)
			ie.Checkpoint = cp
			if err := e.persist(ctx, cp); err != nil {
				yield(agent.Event{}, err)
				return
			}
			yield(agent.Event{
				Type:      agent.EventPaused,
				Step:      r.step,
				AgentName: string(current),
				Result:    ie.Interrupt.Prompt,
				Err:       ie,
			}, nil)
			return
		}
		r.state.clearAnswer(current)
		if err != nil {
			target := node.Policy.ReworkTo
			if target == "" || ctx.Err() != nil {
				yield(agent.Event{}, fmt.Errorf("workflow: node %q: %w", current, err))
				return
			}
			r.state.setFailure(Failure{Node: current, Err: err, Visit: r.visits[current]})
			if !yield(agent.Event{
				Type:      agent.EventStep,
				Step:      r.step,
				AgentName: string(current),
				Result:    "rework",
				Err:       err,
			}, nil) {
				return
			}
			current = target
			continue
		}
		r.state.clearFailure(current)
		r.completed[current] = true

		if !yield(agent.Event{
			Type:      agent.EventStep,
			Step:      r.step,
			AgentName: string(current),
			Result:    routeKey,
		}, nil) {
			return
		}

		if e.checkpointFn != nil || e.store != nil {
			if err := e.persist(ctx, e.checkpoint(r, current, routeKey, nil)); err != nil {
				yield(agent.Event{}, err)
				return
			}
		}

		next, err := e.resolveNext(ctx, current, routeKey, r.state, &r.step, yield)
		if err != nil {
			yield(agent.Event{}, err)
			return
		}
		current = next
	}

	if r.step >= e.maxSteps && current != EndNode {
		yield(agent.Event{}, fmt.Errorf("workflow: exceeded max steps (%d)", e.maxSteps))
		return
	}

	output := r.state.Output()
	if output == nil {
		output = &llm.Response{Content: "workflow completed"}
	}
	if e.autoDelete && e.store != nil && r.id != "" {
		_ = e.store.DeleteCheckpoints(ctx, r.id)
	}
	yield(agent.Event{Type: agent.EventFinal, Response: output}, nil)
}

func (e *Engine) resolveStart() NodeID {
	edges, ok := e.workflow.edges[StartNode]
	if !ok || len(edges) == 0 {
		return ""
	}
	return edges[0].To
}

func (e *Engine) resolveNext(ctx context.Context, current NodeID, routeKey string, state *State, step *int, yield func(agent.Event, error) bool) (NodeID, error) {
	edges, ok := e.workflow.edges[current]
	if !ok || len(edges) == 0 {
		return EndNode, nil
	}
	edge := edges[0]
	switch edge.Type {
	case EdgeDirect:
		return edge.To, nil
	case EdgeConditional:
		if target, ok := edge.RouteMap[routeKey]; ok {
			return target, nil
		}
		if target, ok := edge.RouteMap[""]; ok {
			return target, nil
		}
		return "", fmt.Errorf("workflow: node %q returned route key %q with no matching edge", current, routeKey)
	case EdgeFanOut:
		return e.executeFanOut(ctx, state, edge, step, yield)
	default:
		return edge.To, nil
	}
}

func (e *Engine) executeFanOut(ctx context.Context, state *State, edge Edge, step *int, yield func(agent.Event, error) bool) (NodeID, error) {
	n := len(edge.FanOut)
	errs := make([]error, n)

	var sem chan struct{}
	if e.maxFanOut > 0 && e.maxFanOut < n {
		sem = make(chan struct{}, e.maxFanOut)
	}

	srcStep := *step
	var wg sync.WaitGroup
	for i, target := range edge.FanOut {
		if sem != nil {
			sem <- struct{}{}
		}
		wg.Add(1)
		go func(i int, target NodeID) {
			defer wg.Done()
			if sem != nil {
				defer func() { <-sem }()
			}
			node, ok := e.workflow.nodes[target]
			if !ok {
				errs[i] = fmt.Errorf("workflow: fan-out unknown node %q", target)
				return
			}
			_, err := e.callNode(ctx, node, state, srcStep, true)
			if ie, ok := errors.AsType[*InterruptError](err); ok {
				err = fmt.Errorf("workflow: fan-out branch %q cannot await (%s)", target, ie.Interrupt.Prompt)
			}
			errs[i] = err
		}(i, target)
	}
	wg.Wait()

	var joined []error
	for _, err := range errs {
		if err != nil {
			joined = append(joined, err)
		}
	}
	if len(joined) > 0 {
		return "", errors.Join(joined...)
	}

	for _, target := range edge.FanOut {
		*step++
		yield(agent.Event{
			Type:      agent.EventStep,
			Step:      *step,
			AgentName: string(target),
		}, nil)
	}

	// 扇出后找扇入目标
	for _, target := range edge.FanOut {
		if fanInEdges, ok := e.workflow.edges[target]; ok {
			for _, fe := range fanInEdges {
				if fe.Type == EdgeFanIn {
					return fe.To, nil
				}
			}
		}
	}
	return EndNode, nil
}

// ---- 便捷节点工厂 ----

// AgentNode 把一个 agent.Agent 包装成 NodeFunc。
func AgentNode(a agent.Agent, model, system string) NodeFunc {
	return func(ctx context.Context, state *State) (string, error) {
		msgs := state.Messages()
		m, _ := GetTyped[string](state, "model")
		if model != "" {
			m = model
		}
		sys, _ := GetTyped[string](state, "system")
		if system != "" {
			sys = system
		}
		out := agent.CollectOutcome(a.Run(ctx, llm.Request{
			Model:    m,
			System:   sys,
			Messages: msgs,
		}))
		switch out.Status {
		case agent.StatusDone:
			if out.Response != nil {
				state.AppendMessage(llm.Message{
					Role:    llm.Assistant,
					Content: out.Response.Content,
					Source:  llm.SourceModel,
				})
				state.SetOutput(out.Response)
			}
			return "", nil
		case agent.StatusPaused:
			return "paused", nil
		default:
			return "", out.Err
		}
	}
}

// ConditionNode 创建一个纯逻辑条件判断节点。
func ConditionNode(decide func(ctx context.Context, state *State) (string, error)) NodeFunc {
	return decide
}

// LLMNode 创建一个直接调用 LLM 的节点(不经过 agent 循环)。
func LLMNode(client llm.Client, model, system string) NodeFunc {
	return func(ctx context.Context, state *State) (string, error) {
		msgs := state.Messages()
		m, _ := GetTyped[string](state, "model")
		if model != "" {
			m = model
		}
		sys, _ := GetTyped[string](state, "system")
		if system != "" {
			sys = system
		}
		resp, err := client.Generate(ctx, llm.Request{
			Model:    m,
			System:   sys,
			Messages: msgs,
		})
		if err != nil {
			return "", err
		}
		state.AppendMessage(llm.Message{
			Role:    llm.Assistant,
			Content: resp.Content,
			Source:  llm.SourceModel,
		})
		state.SetOutput(resp)
		return "", nil
	}
}

// TransformNode 创建一个消息转换节点(纯数据处理,不调模型)。
func TransformNode(transform func(ctx context.Context, state *State) error) NodeFunc {
	return func(ctx context.Context, state *State) (string, error) {
		return "", transform(ctx, state)
	}
}
