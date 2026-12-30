# contrib/llm —— provider 无关的 LLM 客户端(独立模块)

对话 / 流式 / embedding / **工具调用(function calling)** 的统一接口 + 失败切换、重试、用量计量、
**输入护栏**中间件,外加一个薄 **agent 循环**(`llm/agent`)。**纯标准库、零外部依赖**
(各家 provider 用 HTTP 直连其 REST API,不引重型 SDK),不 import beauty 核心。

跨模块的分层、数据流和能力边界见 [LLM 与 Agent 架构](../../docs/llm-agent.md)。

```bash
go get github.com/rushteam/beauty/contrib/llm@latest
```

## 按任务选入口

一次生成或抽取先用 `llm.Client`，固定路径用 `Chain`、`Router`、`Parallel` 或 `workflow`。需要模型根据工具结果决定下一步时用 `Runner`，需要根据输入动态拆分任务时用 `Orchestrator`。增加调用轮次前，可用 `eval.Suite` 对比质量、用量和延迟。

五种工作流、投票和评测都有独立的 Go 示例。进入 `contrib/llm` 后可直接运行，无需 API Key。

```bash
go test ./agent ./agent/eval -run '^Example(Chain|Router|Parallel|VoteSelector|Orchestrator|VerifyLoop|Suite)$' -v
```

见 [工作流示例](agent/example_test.go) 和 [评测示例](agent/eval/suite_test.go)。

## 核心接口

整个模块围绕两个方法构建:

```go
type Client interface {
    Generate(ctx context.Context, req Request) (*Response, error)       // 非流式
    Stream(ctx context.Context, req Request) iter.Seq2[Chunk, error]    // 流式迭代器
}
```

流式基于 Go 1.22+ 的 `iter.Seq2` 迭代器——天然背压(`break` 即停、无 goroutine 泄漏)、
零额外 goroutine、可直接 `for-range` 消费:

```go
type Chunk struct {
    Delta         string          // 增量文本
    ToolCalls     []ToolCall      // 流式工具调用(结束时填充完整列表)
    Usage         *Usage          // 最后一个 chunk 带最终用量
    ThinkingDelta string          // 思考过程增量(extended thinking)
    Thinking      string          // 完整思考文本(结束时)
}
```

## 用法

```go
import (
    "github.com/rushteam/beauty/contrib/llm"
    "github.com/rushteam/beauty/contrib/llm/openai"
    "github.com/rushteam/beauty/contrib/llm/anthropic"
)

cli := openai.New(os.Getenv("OPENAI_API_KEY"))        // 或 anthropic.New(...)
resp, _ := cli.Generate(ctx, llm.Request{
    Model:    "gpt-4o",
    System:   "You are concise.",
    Messages: []llm.Message{{Role: llm.User, Content: "hello"}},
})
fmt.Println(resp.Content, resp.Usage)

// 流式
for chunk, err := range cli.Stream(ctx, req) {
    if err != nil { break }
    fmt.Print(chunk.Delta) // 增量 token
}

// 流式 → 完整 Response(不需要逐 chunk 消费时)
resp, err := llm.Collect(cli.Stream(ctx, req))
```

## 中间件(组合 llm.Client)

```go
// 主用 Anthropic,挂了自动切 OpenAI;各自再包重试与计量。
cli := llm.Metered(
    llm.Fallback(
        llm.Retry(anthropic.New(k1), 3, 200*time.Millisecond),
        openai.New(k2),
    ),
    func(ctx context.Context, model string, u llm.Usage, d time.Duration) {
        // 上报 token/成本/延迟:接 OTel、日志或账单系统(policy 由你定)
    },
)
```

- **`Fallback(clients...)`**:按序尝试,前者出错切下一个(跨 provider/模型高可用)。
- **`Retry(c, n, delay)`**:指数退避 + 随机 Jitter 重试(delay × 2^i × [0.5,1.5)),防雷群;流式已开始产出不重试。
- **`StallTimeout(c, idle)`**:流式空闲超时,连续 `idle` 收不到 chunk 就取消请求并返回 `ErrStreamStalled`
  (只计等待上游的时间)。首个 chunk 前卡住由外层 `Retry` 重试;已产出部分内容后卡住,交给 agent 的
  `Recovery.MaxRegenerations` 丢弃重来。`IsTransient(err)` 判断错误是否值得重试(卡住、限流、5xx、连接中断)。
- **`Metered(c, hook)`**:生成完成后回调用量与耗时——接哪(OTel/日志/账单)由你定,故本包不绑 OTel。
- **`Budget(c, maxTokens)`**:累计 token 预算;超限立即返回 `ErrBudgetExceeded`。`.Used()` / `.Remaining()` / `.Reset()` 观察与重置。
- **`NewBudgetPool(name, max)` + `WithBudgetPool(c, node)`**:可嵌套的层级预算(run ⊂ session ⊂ 租户)。
  一次调用计入所有祖先;任一层耗尽则在发起前拒绝,错误文本带出层名。`Child(name, max)` 建子节点,`max<=0` 只统计不限额。
- **`Guard(c, checks...)`**:调下游前跑**输入**护栏,任一命中即拦截返回 `*GuardError`(见下)。
- **`GuardOutput(c, checks...)`**:模型回复后跑**输出**护栏;命中则 Generate 返错,Stream yield error。

## 工具调用(function calling)

`Request.Tools`(`[]ToolDef`,入参用 JSON Schema)声明可调用工具,`Request.ToolChoice`
控制策略(`""`/`auto`/`none`/`required`/具体工具名);模型要求调用时,结果落在
`Response.ToolCalls`。回传工具结果用一条 `Role: llm.Tool` + `ToolCallID` 的消息。
OpenAI 与 Anthropic 的线上格式(`tool_calls` vs `content blocks`)由各 provider 自动翻译,
你只面对中立的 `ToolDef`/`ToolCall`。

```go
resp, _ := cli.Generate(ctx, llm.Request{
    Model:    "gpt-4o",
    Messages: []llm.Message{{Role: llm.User, Content: "北京天气?"}},
    Tools:    []llm.ToolDef{{Name: "get_weather", Description: "查天气",
        Parameters: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`)}},
})
for _, tc := range resp.ToolCalls { /* 执行 tc,把结果作为 Role:llm.Tool 消息回传 */ }
```

> 流式(`Stream`)支持文本增量推送与流式 tool_calls 解析(OpenAI / Anthropic 均已实现)。
> provider 不支持时自动回退 `Generate`。

## agent 循环(`llm/agent`)

`agent.Runner` 把"模型→调工具→喂回结果→再生成"的循环自动化,直到模型给出终态文本或到达
`MaxSteps`(默认 8)。未知工具/工具出错会作为错误文本喂回让模型自愈,不中断循环。

### 统一的 Agent 接口

所有编排原语(Runner / Chain / Team / Parallel / BestOfN / VerifyLoop)实现同一个
`Agent` 契约,可互相嵌套:

```go
type Agent interface {
    Run(ctx context.Context, req llm.Request, opts ...Option) iter.Seq2[Event, error]
    Continue(ctx context.Context, runID string, resolutions []Resolution, opts ...Option) iter.Seq2[Event, error]
    Info() Info
}
```

返回统一的 `iter.Seq2[Event, error]`——流式消费 `for-range`、非流式用 `CollectOutcome` 收束:

```go
import "github.com/rushteam/beauty/contrib/llm/agent"

r := &agent.Runner{
    Client: cli, // 任意 llm.Client(可叠 Fallback/Retry/Metered/Guard)
    Tools: []agent.Tool{
        agent.Func("get_weather", "查天气",
            json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`),
            func(ctx context.Context, args json.RawMessage) (string, error) {
                return `{"temp":25,"cond":"晴"}`, nil
            }),
    },
}

// 方式一:流式消费事件
for ev, err := range r.Run(ctx, llm.Request{Model: "gpt-4o",
    Messages: []llm.Message{{Role: llm.User, Content: "北京天气?"}}}) {
    if err != nil { return err }
    switch ev.Type {
    case agent.EventToken:
        fmt.Print(ev.Result) // 增量文本
    case agent.EventToolResult:
        log.Println(ev.ToolCall.Name, ev.Result)
    case agent.EventFinal:
        fmt.Println("\n>", ev.Response.Content)
    case agent.EventPaused:
        // ev.Requirements / ev.RunID → Continue
    case agent.EventError:
        return ev.Err
    }
}

// 方式二:不需要事件流,直接拿结果
out := agent.CollectOutcome(r.Run(ctx, req))
resp, err := out.Final()
fmt.Println(resp.Content)
```

同轮多个 tool_call **默认并行**;串行:`ParallelTools: agent.Bool(false)`。

工具来源与本包解耦:`agent.Tool.Call` 是普通函数,把 [`contrib/mcp`](../mcp) 的远程工具
(`session.CallTool`)适配成 `agent.Tool` 只需几行(见 [`contrib/mcpagent`](../mcpagent)),
故本包不 import mcp、保持零依赖。

### Per-run Options(类型安全覆盖)

`Run` 的 `opts ...Option` 支持 per-run 覆盖,不侵入 Runner 结构:

```go
// 本次用 gpt-4o,最多跑 16 步,追加临时工具
for ev, err := range r.Run(ctx, req,
    agent.WithModel("gpt-4o"),
    agent.WithMaxSteps(16),
    agent.WithTemperature(0.7),
    agent.WithTools(extraTools),
) { ... }
```

可用选项:`WithModel`、`WithSystem`、`WithMaxSteps`、`WithTemperature`、`WithTools`、
`WithResponseFormat`。泛型 `GetOption[T]` 查找,多个同类型 last-wins。

### 双层中间件体系

**Agent 级中间件**(`AgentMiddleware`)包裹整个 run 流程,与 Provider 级(Client 装饰器)分层:

```go
// Agent 级:整轮 agent 运行的 wrap-around(日志、评估、重试、OTel 等)
r := &agent.Runner{
    Client: cli,
    Tools:  tools,
    Middlewares: []agent.AgentMiddleware{
        agent.LoggingMiddleware(slog.Info),
        agent.OTelMiddleware(otelCfg),
        agent.EvaluatorMiddleware(evalFunc, 3),
    },
}
```

| 层 | 作用域 | 典型用途 |
|---|---|---|
| **Provider 级**(`llm.Client` 装饰器) | 每次模型调用 | Fallback / Retry / Guard / Budget / Cache |
| **Agent 级**(`AgentMiddleware`) | 整轮 agent 运行 | 日志 / OTel trace / Evaluator loop / 来源标记 |
| **Hooks**(细粒度回调) | 步级 waterfall | BeforeModel / AfterModel / OnChunk / BeforeTool / AfterTool |

内置 Agent 中间件:
- `LoggingMiddleware`:运行前后记录请求/响应摘要
- `EvaluatorMiddleware`:运行后用评估函数检查,不达标则带反馈重跑
- `SourceAttributionMiddleware`:自动给事件标记 AgentName
- `OTelMiddleware`:OpenTelemetry GenAI 语义约定 trace + metrics

### History / Context Provider 分离

把**历史管理**和**上下文注入**解耦为独立接口:

```go
r := &agent.Runner{
    Client:   cli,
    Tools:    tools,
    // 历史:自动加载/持久化会话历史
    HistoryProv: agent.NewInMemoryHistoryProvider(),
    // 上下文:RAG 检索注入、Skills 注入等
    ContextProvs: []agent.ContextProvider{
        agent.RAGContextProvider(myRetriever),
    },
    SessionID: "session-123",
}
```

| 接口 | 职责 | 调用时机 |
|---|---|---|
| `HistoryProvider` | 会话历史的加载与持久化 | `Invoking` 前插历史 → `Invoked` 持久化 |
| `ContextProvider` | RAG / Skills / 环境等临时上下文 + 工具 | `Invoking` 追加上下文 → `Invoked` 可选回写 |

消息自动标记 `Source`(SourceHistory/SourceContext/SourceModel/SourceTool...),
持久化时按来源过滤——避免 history 消息被重复存储。

### 工具权限三态 + 多 Agent 薄编排

- **Permission**:`PermitAllow`(默认) / `PermitAsk`(整轮原子暂停,待 `Continue`) / `PermitDeny`(策略拒绝)。
- **AgentAsTool**:把子 `Agent`(任意实现,不限 `*Runner`)包成工具,父 agent 可委托子任务;子 Paused 会冒泡到父。
- **Chain**:按序跑多个 agent(上一步终态文本作为下一步输入);任一步 Paused 则整链暂停。

```go
sub := &agent.Runner{Client: cli, Tools: researchTools}
parent := &agent.Runner{Client: cli, Tools: []agent.Tool{
    agent.AgentAsTool("research", "调研子任务", sub, agent.WithAgentToolModel("gpt-4o")),
    {Def: dangerDef, Call: dangerCall, Permission: agent.PermitAsk},
}}

chain := &agent.Chain{Steps: []agent.ChainStep{
    {Name: "draft", Runner: drafter, Model: "gpt-4o"},
    {Name: "review", Runner: reviewer, Model: "gpt-4o", System: "严格审稿"},
}}
out := agent.CollectOutcome(chain.Run(ctx, req))
resp, _ := out.Final()
```

### 工具并发控制

同一轮默认允许工具并行，`Runner.ParallelTools = agent.Bool(false)` 可将整轮改为串行。
给共享资源的工具设置相同的 `Tool.SerialGroup`，同一 Runner 中这些调用便互斥。
同一轮按模型给出的顺序执行组内调用，其他组和未分组的工具仍可并行。
`TypedFunc` 可用 `agent.WithToolSerialGroup("catalog-writes")` 设置串行组。

`apply_patch` 和前台 `shell` 会按工作目录自动分组。配置沙箱时，前台 shell 可通过
绝对 `WorkDir` 参与自动分组。使用沙箱相对路径时，可以在注册工具前手动设置
`Tool.SerialGroup`。后台 `shell_start` 启动后立即返回，后台进程的生命周期由 `Jobs` 管理。

### 工具参数和纠错提示

`TypedFunc` 和 `NewTypedOutput` 共用字段标签，支持嵌套结构。用工具描述明确说明调用时机和边界，参数标签补充含义与约束。

```go
type SearchInput struct {
    Query string `json:"query" description:"搜索关键词" example:"审批续跑"`
    Scope string `json:"scope" description:"资料范围" enum:"docs,code" example:"docs"`
    Limit int    `json:"limit" minimum:"1" maximum:"20" example:"5"`
}
```

`enum` 以逗号分隔标量，字符串直接填写，其他类型使用 JSON 字面量。`example` 写入 Schema 的 `examples` 数组。生成时检查标签格式与示例，具体 provider 支持的 Schema 关键字可能不同。运行时设置 `Runner.ValidateToolArgs = true` 才会在调用前校验。工具可以返回 `&agent.ToolError{Code: "bad_id", Message: "无此条目", Hint: "先列出可选条目"}`，模型将收到以 `error: ` 开头的 JSON 错误信息。仅填写允许发给模型的内容。

### 路由和动态子任务

- `Router.Route` 接受请求副本并返回分类名，`Routes` 把分类映射到已配置的 Agent。未知分类走可选的 `Fallback`，分类过程报错会直接返回。
- `Orchestrator.Plan` 用规则或结构化模型输出构造 `[]agent.Task`。先检查所有任务的 worker 和输入，再把各任务的 `Input` 作为唯一用户消息交给对应 worker。其余请求设置和运行选项沿用原请求。默认最多 16 个任务、4 个并发，分别由 `MaxTasks` 和 `MaxParallel` 调整。复用同一个 worker 时，其依赖也须支持并发。
- 结果按计划顺序拼接，默认缺少任何分支结果即失败。自定义 `Combine` 可处理部分失败的 nil 分支。两种编排都可在原实例上 `Continue`，需提交全部审批决议，直接使用返回的 `Requirement.ID`。进程重启后需重新建立任务，涉及写入时由业务保证幂等。

### 规划 / 团队 / 策略包装

`RunOutcome.Status` 为 `done` / `paused` / `error`。`out.Final()` 在 Done 时返回 `*Response`,Paused 时返回 `ErrPaused`。

**Planner 接缝 + ReActPlanner**:给 `Runner.Planner` 赋值即在首轮前注入规划指令、并对每轮响应做后处理。
`ReActPlanner` 让模型按 `/*PLANNING*/`→`/*REASONING*/`/`/*ACTION*/` 组织输出、以 `FINAL ANSWER:` 收尾,
并把终态文本收敛为干净答复(纯字符串处理,零配置可用,标记可覆盖)。

```go
r := &agent.Runner{Client: cli, Planner: &agent.ReActPlanner{}}
// 模型输出 ".../*PLANNING*/...\nFINAL ANSWER: 42" → resp.Content 收敛为 "42"
```

**Team(多 agent 移交)**:成员在终态文本里写 `HANDOFF: <成员名> <输入>` 即把控制权交给同伴;无标记即终态。
每次移交都过 **loop-safety 护栏**——`MaxHandoffs`(默认 16)上限 + 滑动窗口重复检测(窗口内不同目标数 <
`MinUnique` 判为 A↔B 打转),避免无限委托。

```go
team := &agent.Team{
    Members: map[string]agent.Agent{"researcher": r1, "writer": r2},
    Entry:   "researcher",
    Config:  agent.HandoffConfig{MaxHandoffs: 8},
}
out := agent.CollectOutcome(team.Run(ctx, req))
resp, _ := out.Final() // researcher 可 "HANDOFF: writer ..." 移交给 writer
```

**策略包装器**(在任意 `Agent` 之上再包一层运行策略,判定/校验逻辑是 policy,由你注入):

- **`BestOfN`**:并行跑 N 次,用 `Selector` 选最佳(默认 `LongestSelector`;可换成让另一个模型打分)。
- `BestOfN.Select = agent.VoteSelector(0, nil)` 按去掉首尾空白的正文投票。默认要求成功返回的候选中过半，可指定绝对票数与分组函数。并列或票数不足返回 `ErrNoConsensus`。用 `RunOutcome.Usage` 查看所有候选的总用量。
- `VerifyLoop` 每轮发送 `EventVerification`，记录 `Round`、`Passed`、`Feedback` 和 `Exhausted`。默认最多 3 轮，耗尽时仍返回最后回复，此时 `out.IsDone()` 为真，`out.Verification.Passed` 为假。设置 `Strict: true` 后耗尽返回 `ErrVerificationFailed`。审批恢复延续原轮次。中间步骤和工具事件可观测，草稿 token 不直接推给用户。仅把已验收的最终内容用于需要质量保证的操作。

```go
best := &agent.BestOfN{Agent: r, N: 3}                 // Select 为 nil → 选最长
loop := &agent.VerifyLoop{Agent: best, MaxRounds: 3,   // 包装器可任意嵌套
    Verify: func(ctx context.Context, resp *llm.Response) (ok bool, feedback string, err error) {
        return check(resp.Content) // 跑断言 / bash / 再问模型……都行
    }}
out := agent.CollectOutcome(loop.Run(ctx, req))
resp, _ := out.Final()
```

**`Parallel`(并发扇出 + 合并)**:把**不同的** Agent 并发跑同一 Request,再用可插拔 `Combiner` 合并
——补齐了组合家族里「并发」这一维度(`Chain` 串行、`Team` 路由、`BestOfN` 同 Agent 跑 N 次、
`Parallel` 不同 Agent 并发)。

```go
p := &agent.Parallel{Agents: []agent.Agent{legal, finance, tech}} // 默认拼接
// 或注入自定义合并:投票 / 取最优 / 再交给一个模型综合
p.Combine = func(ctx context.Context, req llm.Request, cands []*llm.Response) (*llm.Response, error) { ... }
out := agent.CollectOutcome(p.Run(ctx, req))
resp, _ := out.Final()
```

**事件父子归因**:每条 `Event` 都带 `AgentName`(`Runner.Name`)与 `TriggerType`/`TriggerID`
(`TriggerUser`/`TriggerToolCall`/`TriggerTransfer`),多 agent 场景下可归因「由谁 / 因何触发」。

> 可运行示例见 [`agent/example_test.go`](agent/example_test.go)(`go test -run Example ./agent/`,离线 stub、无需 key)。

### 工作流图引擎(`llm/agent/workflow`)

声明式图编排,适合条件分支、循环审批、动态路由等用 Chain/Team 难以表达的复杂场景:

```go
import "github.com/rushteam/beauty/contrib/llm/agent/workflow"

w, _ := workflow.NewBuilder("support-flow").
    AddNode("classify", workflow.LLMNode(cli, "gpt-4o-mini", "判断用户问题类型")).
    AddNode("tech", workflow.AgentNode(techAgent, "gpt-4o", "技术支持")).
    AddNode("sales", workflow.AgentNode(salesAgent, "gpt-4o", "销售咨询")).
    AddEdge(workflow.StartNode, "classify").
    AddConditionalEdge("classify", map[string]workflow.NodeID{
        "tech":  "tech",
        "sales": "sales",
    }).
    AddEdge("tech", workflow.EndNode).
    AddEdge("sales", workflow.EndNode).
    Build()

engine := workflow.NewEngine(w, workflow.WithMaxSteps(20))
for ev, err := range engine.RunIter(ctx, req) {
    if err != nil { break }
    fmt.Println(ev.Type, ev.Result)
}
```

核心概念:
- **Node**:执行单元(agent 调用、LLM 调用、条件判断、数据变换)
- **Edge**:节点连接(直连、条件路由、扇出/扇入)
- **State**:类型安全的可变状态容器,在节点间传递
- **Engine**:执行器,支持 `Run`(同步) / `RunIter`(迭代器) / `WithCheckpointFunc`(检查点回调) / `Resume`(从检查点继续)

内置节点工厂:`AgentNode`、`LLMNode`、`ConditionNode`、`TransformNode`。

**失败策略与受控返工**:节点可声明失败后的走向,"评审不通过打回实现"无需手写环:

```go
b.AddNode("implement", implementFn, workflow.WithMaxVisits(3)).             // 最多执行 3 轮
  AddNode("review", reviewFn,
      workflow.WithRetry(2, time.Second),                                    // 原地重试 2 次
      workflow.WithReworkTo("implement"))                                    // 仍失败则打回 implement
// implement 内用 state.LastFailure() 读取评审意见;超过轮数返回 ErrVisitLimit。
```

**定义指纹**:`Workflow.Fingerprint()` 覆盖节点、版本(`WithVersion`)、策略与边,写入 Checkpoint;
流程定义变化后 `Resume` 返回 `ErrDefinitionChanged`,避免一次执行前后跑在两套流程上。

**持久化与跨进程恢复**:Checkpoint 中的 State 是产生时刻的快照,整个 Checkpoint 可 `json.Marshal`
存库,任意进程 `json.Unmarshal` 后交给 `Engine.Resume`。State 的值以 JSON 形式恢复,`GetTyped[T]`
首次读取时解码;值必须可 JSON 编码,快照对指针/map 类值是浅拷贝(修改时 `Set` 新值而非原地改)。

**人工关口**:节点里调用 `workflow.Await` 即可暂停等待审批,`ApprovalNode` 是现成的审批节点:

```go
b.AddNode("review", workflow.ApprovalNode("请审核草稿", func(s *workflow.State) any {
    v, _ := workflow.GetTyped[string](s, "draft"); return v
}), workflow.WithReworkTo("draft"))                          // 驳回 → 带意见打回 draft

_, err := eng.Run(ctx, req)
var ie *workflow.InterruptError
if errors.As(err, &ie) { save(ie.Checkpoint) }               // 存库,通知审批人
// ……审批人提交后(可在另一进程)
out, err := eng.Resume(ctx, cp, workflow.WithAnswer(workflow.Answer{Approved: true}))
```

关口节点在 Resume 时会重新执行,`Await` 之前的逻辑应保持幂等;扇出分支内不能 `Await`。

**检查点存储与回溯**:`WithCheckpointStore(store)` 后,每次执行都有 RunID(事件的 `RunID`,
可用 `WithRunID` 指定),每步检查点自动入库;`ResumeRun(ctx, runID, ...)` 从最新检查点恢复,
`ListCheckpoints` 取全部历史,把其中任意一个交给 `Resume` 即从那一步重跑(时间回溯)。
内置 `MemoryCheckpointStore`;`contrib/llmcheckpoint` 的 `RedisStore`/`SQLiteStore` 同时实现
`agent.RunStore` 与 `CheckpointStore`(`WithMaxWorkflowCheckpoints` 限制保留条数)。
默认不自动删除;`WithAutoDeleteCheckpoints` 在成功跑完后清理,失败或停在关口时保留;也可自行
`DeleteCheckpoints` / 配 TTL。

```go
store, _ := llmcheckpoint.NewRedis(rdb, llmcheckpoint.WithMaxWorkflowCheckpoints(50))
eng := workflow.NewEngine(w, workflow.WithCheckpointStore(store), workflow.WithAutoDeleteCheckpoints())
_, err := eng.Run(ctx, req, workflow.WithRunID("order-42"))
// ……审批后
out, err := eng.ResumeRun(ctx, "order-42", workflow.WithAnswer(workflow.Answer{Approved: true}))
```

**作为 Agent 组合**:`engine.AsAgent(name, desc)` 返回 `agent.Agent`,可放进 `Chain`/`Team`/`Handoff`。
关口暂停变成 `EventPaused`,其 Requirement 的工具名是 `workflow.GateToolName`、参数是 `GateRequest`
(节点、路径、提示、数据);`Continue` 时以 `Resolution.Approved`/`Reason`/`Data` 映射为
`Answer.Approved`/`Comment`/`Data`。未配置存储时自动使用内存存储。

**子工作流**:`SubworkflowNode(sub)` 把另一个 Engine 当作节点运行,子流程里的关口会冒泡成父流程的
暂停,`Interrupt.Path` 给出从父节点到实际关口的路径;对父流程 `Resume` 即把答复转交给子流程。
子流程完成后其输出写入父节点输出,并追加为一条 assistant 消息。

**可视化与节点级追踪**:`w.Mermaid()` 导出 Mermaid flowchart(条件分支、扇出/扇入、返工、
重试次数都会画出),`MermaidHighlight(cp)` 按检查点给已完成/停在关口的节点着色。
`WithNodeTrace(fn)` 在每次节点尝试后回调 `NodeTrace`(runID、步号、第几次尝试、耗时、路由键、错误、
是否暂停、是否扇出分支);`WithTracer(t)` 用 `agent.Tracer` 为每次尝试开 `SpanWorkflow` span,
节点里的模型/Agent 调用沿 ctx 自动成为子 span。

```go
eng := workflow.NewEngine(w,
    workflow.WithTracer(myOTelBridge),
    workflow.WithNodeTrace(func(ctx context.Context, t workflow.NodeTrace) {
        slog.InfoContext(ctx, "node", "run", t.RunID, "node", t.Node, "attempt", t.Attempt, "cost", t.Duration, "err", t.Err)
    }))
fmt.Println(w.Mermaid(workflow.MermaidHighlight(cp)))
```

### 运行租约与取消

Store 实现 `RunCoordinator` 时(`MemoryRunStore`、`llmcheckpoint` 的 Redis/SQLite),Runner 在 `Run` 与
`Continue` 期间持有排他租约并自动续约,续约失败或被接管时立即停止,避免多副本双跑。
`Runner.Cancel(ctx, runID)` 取消正在执行的 run:本进程内立即生效;run 在其他副本时经
`RunCanceler` 写入取消标记,持有者在下次续约(至多 `RunLeaseTTL/3`)时停止,结果错误包装 `ErrRunCancelRequested`。

### 运行事件分页与重连

为 `httpui.Handler` 配置 checkpoint Store 并与 Runner 共用，HTTP 执行和后台 Runner 都可
通过同一份日志恢复事件。序号从 1 开始，在每个 `run_id` 内递增。

- `GET /events/page?run_id=…&after=0&limit=100` 返回 JSON。用响应里的 `cursor` 翻页，`has_more` 表示当次读取还有后续事件。
- `GET /events?run_id=…&follow=true` 以 SSE 补读历史并继续等待新事件。重连时使用 `Last-Event-ID` 或 `after`，SSE 中的 `id` 与 JSON 的 `sequence` 一致。
- 带事件日志的 `POST /run` 和 `POST /continue` 在客户端断线后继续执行和记录。审批暂停可以在原 run 上继续，订阅会等到完成或出错。

### 效果评测(`llm/agent/eval`)

提示词/模型/流程改动的灰度与对比原语:`Bucket`/`InCanary` 稳定分桶;`Arm` 累计一次成功/返工/失败,
`GradeOutcome`(从 `RunOutcome`)与 `Tracker`/`Track`(从 Runner 或 workflow 事件流,能看到工具报错、
重新生成、用户插话、节点返工)把一次运行评为 `Clean`/`Reworked`/`Failed`;
`ProbWorse` 用 Beta 后验精确计算"候选组更差"的概率,`Decide` 据此给出继续/通过/止损;
`Compare` 换位双评(两轮一致才采信)抵消 LLM 裁判的位置偏好,`LLMJudge` 是基于 `llm.Client` 的裁判实现。

离线对照用 `eval.Suite{Cases: cases, Baseline: oldAgent, Candidate: newAgent}.Run(ctx)`。每个 `eval.Case` 提供请求和可选的 `Check` 验收函数。`WantTools` 为 nil 时跳过工具选择检查，空切片要求全程不使用工具，其他值按工具名及次数比对。共享验收规则放入 `Evaluators`。使用隔离的会话和模拟工具，避免两组互相影响或重复写入。

报告保留每对样本、验收错误与两组汇总。`SuccessRate()` 包含返工后通过的用例，`CleanRate()` 只算一次通过。校验耗尽、执行错误和离线未完成的审批都计为失败。没有业务断言时，正常完成只能证明执行成功。工具统计依赖可见的工具事件，`Usage` 以每段 Run / Continue 的事件为准。路由、规划、校验或合并回调中自行发起的模型调用，需在客户端用 `llm.Metered` 另行计量。

### OTel 可观测性(`OTelMiddleware`)

遵循 OpenTelemetry GenAI 语义约定的 agent 中间件。本包不直接依赖 OTel SDK——通过回调接口注入:

```go
otelCfg := agent.OTelConfig{
    Tracer:  myOTelTracer,   // 实现 agent.Tracer 接口
    Metrics: myOTelMetrics,  // 实现 agent.MetricRecorder 接口
}
r := &agent.Runner{
    Client:      cli,
    Tools:       tools,
    Middlewares: []agent.AgentMiddleware{agent.OTelMiddleware(otelCfg)},
}
```

自动 trace:agent 整轮运行、每步模型调用、每次工具执行。自动 metrics:耗时、token 用量、工具调用计数。

### 结构化输出(`llm.TypedOutput`)

从 Go 类型自动生成 JSON Schema,类型安全地反序列化模型响应:

```go
type Review struct {
    Score   int    `json:"score"`
    Summary string `json:"summary"`
}

out, _ := llm.NewTypedOutput[Review]("review")
req := llm.Request{Model: "gpt-4o", Messages: msgs, ResponseFormat: out.Format()}
resp, _ := cli.Generate(ctx, req)
review, _ := out.Unmarshal(resp) // review 是 Review 类型
```

### 鲁棒性开关(工具参数容错 / 上下文压缩 / 消息合并)

三个 opt-in、纯确定性(不额外调模型)的开关,按需打开:

- **`RepairToolArgs`**:模型给出的 tool_call 参数常"几乎合法"(尾逗号、单引号、裸 key、被 ``` 围栏包住、
   JS/Py 常量、注释)。开启后,当参数 `json.Valid` 失败时先用 `agent.RepairJSON` 尽力修复。
- **`ValidateToolArgs`**:参数修复后仍用 `Tool.Def.Parameters`(JSON Schema 子集,见 `contrib/llm/schema`)校验。
  不通过则工具不被调用,错误文本(含 JSON 路径)作为工具结果回给模型。
- **`OutputSchema`** + **`OutputRetries`**:终态文本需符合给定 Schema;不符合时把错误回灌,最多重试 2 次
  (负数关闭),仍不符合返回 `agent.ErrOutputSchema`。外层 ```json 包裹会先剥掉。
- **`CompactionStallLimit`**:连续 N 次压缩后上下文没有变小即返回 `compaction.ErrCompactionStalled`(默认 3)。
  未改动内容不计数。
- **`Compaction`**:可插拔的上下文压缩策略(`compaction.Strategy`),在每轮模型调用前压缩历史。
  内置策略:`SlidingWindow`(滑动窗口)、`Truncation`(截断)、`ToolResults`(压缩工具结果)、
  `Summarization`(摘要,需调模型)。
- **`MergeConsecutive` / `MergeMessagesHook`**:合并相邻同角色消息,用于要求角色严格交替的 provider。
- **`Recovery.MaxRegenerations`**:流式已产出部分内容后遇到临时错误(`llm.IsTransient`)时,先发
  `EventDiscard`(检查点里是 `token.discard`)作废本步已推送的 token,再整条重新生成。默认 0(不重来);
  打开前确认前端收到 `EventDiscard` 会清空本步文本,否则会显示重复内容。

```go
r := &agent.Runner{
    Client:         llm.Retry(llm.StallTimeout(cli, 2*time.Minute), 3, 200*time.Millisecond),
    Tools:          tools,
    RepairToolArgs: true,
    Compaction:     compaction.NewSlidingWindow(6000, 4),
    Recovery:       &agent.Recovery{MaxRegenerations: 2},
    Hooks:          agent.Hooks{BeforeModel: agent.MergeMessagesHook("")},
}
```

### 大输出转存(`llm/agent/artifact`)

工具输出超过阈值(默认 16 KiB)时,原文存进 `artifact.Store`,模型只拿到头尾预览和一个 `art_…` 引用;
需要细节时用 `read_artifact` 按字节区间分段读(单次默认最多 8 KiB,按 UTF-8 边界对齐)、
`search_artifact` 字面检索(返回偏移、行号、上下文片段)。和 `compaction.ToolResults` 的截断不同,原文不丢。

```go
import "github.com/rushteam/beauty/contrib/llm/agent/artifact"

off := &artifact.Offloader{} // 默认进程内 MemoryStore(64 MiB,超出按写入顺序淘汰)
r := &agent.Runner{Client: cli, Tools: append(off.Wrap(tools...), off.Tools()...)}
```

`Wrap` 包不到的工具(如 `ContextProvider` 注入的)可在 `Hooks.AfterTool` 里调 `off.Offload`。
`Store` 只有 `Put(ctx, id, data)` / `Get(ctx, id)` 两个方法,接 beauty 核心的 `pkg/store/blob` 几行即可:

```go
type blobStore struct{ b blob.Bucket }

func (s blobStore) Put(ctx context.Context, id string, data []byte) error {
    return s.b.Put(ctx, "artifacts/"+id, bytes.NewReader(data), nil)
}
func (s blobStore) Get(ctx context.Context, id string) ([]byte, error) {
    rc, _, err := s.b.Get(ctx, "artifacts/"+id)
    if errors.Is(err, blob.ErrNotFound) {
        return nil, artifact.ErrNotFound
    }
    if err != nil {
        return nil, err
    }
    defer rc.Close()
    return io.ReadAll(rc)
}
```

### 人工审批 / 暂停续跑(human-in-the-loop)

给敏感工具标 `Permission: agent.PermitAsk`。同轮一旦出现 Ask,**整轮工具都不执行**
(原子暂停),事件流产出 `EventPaused`。调用方决议后 `Continue`:

```go
r := &agent.Runner{Client: cli, Tools: []agent.Tool{{Def: ..., Call: ..., Permission: agent.PermitAsk}}}
out := agent.CollectOutcome(r.Run(ctx, req))
if out.IsPaused() {
    var resolutions []agent.Resolution
    for _, rq := range out.Requirements {
        ok := askHuman(rq.ToolCall)
        resolutions = append(resolutions, agent.Resolution{ID: rq.ID, Approved: ok, Reason: "需确认"})
    }
    out = agent.CollectOutcome(r.Continue(ctx, out.RunID, resolutions))
}
resp, err := out.Final()
```

需要进程内阻塞审批时,用可选适配器(不进 Runner 核心):

```go
a := agent.SyncHITL(r, func(ctx context.Context, tc llm.ToolCall) (agent.Resolution, error) {
    return agent.Resolution{Approved: askHuman(tc)}, nil
})
out := agent.CollectOutcome(a.Run(ctx, req)) // 内部自动 Continue 直到 Done/Error
```

### 会话记忆(`llm/agent/session`)

`session.Manager` 在任意 `Agent` 之上加多轮记忆:持久化对话历史,超长时滚动摘要。
内置 `MemoryStore` 与 **`FileStore`(JSON 落盘)**;生产 SQLite/Redis 见 [`contrib/llmsession`](../llmsession)。

```go
store, _ := session.NewFileStore("./data/sessions")
mgr := &session.Manager{Store: store,
    Summarizer: &session.Summarizer{Client: cli, Model: "gpt-4o-mini", MaxMessages: 20, KeepRecent: 6}}
out := mgr.Run(ctx, "session-123", r, llm.Request{Model: "gpt-4o",
    Messages: []llm.Message{{Role: llm.User, Content: "接着上次说"}}})
resp, _ := out.Final()
```

使用 `mgr.ForkAtTurn(ctx, "session-123", "session-branch", out.RunID)`，可从已完成的顶层轮次
创建独立会话。分支保留该轮及之前的消息和工具往返，并可按新 ID 继续 `Run`。
详见[会话分叉](agent/session/README.md#按完整轮次分叉)。

### 长期记忆工具(`llm/agent/memory`)

跨会话的薄记忆:`memory_add` / `memory_search` / `memory_delete`,默认可挂到 `Runner.Tools`。
内存实现用子串检索;语义检索用 [`contrib/memoryvector`](../memoryvector)(Embedder + vector)。

```go
import (
    "github.com/rushteam/beauty/contrib/llm/agent/memory"
    "github.com/rushteam/beauty/contrib/memoryvector"
    "github.com/rushteam/beauty/contrib/vector"
)

mem, _ := memoryvector.New(openai.New(key), vector.NewMemoryStore())
r.Tools = append(r.Tools, memory.Tools(mem, "user-42")...)
```

### 检索增强(`llm/agent/rag`)

`rag.New(retriever, ...)` 是一个 `ContextProvider`:运行前用最后一条用户消息检索,把结果按 `[1] 标题 (出处)`
编号注入,并提示模型用 `[n]` 标注引用;`WithSearchTool` 再给模型一个检索工具做追问检索,
同一次运行内编号连续、同一文档编号不变。`WithOnRetrieve` 拿到带 `Ref` 的文档,配合 `rag.Cited(answer)`
把回答里的 `[n]` 映射回出处。检索源实现 `rag.Retriever`,或用 `rag.FromMemory` 接 `memory.Store`。

```go
p := rag.New(rag.FromMemory(mem, "user-42"),
    rag.WithTopK(4), rag.WithMinScore(0.3), rag.WithMaxDocChars(800),
    rag.WithSearchTool("", ""),                                  // 默认名 search_knowledge
    rag.WithOnError(func(ctx context.Context, err error) {}),    // 检索失败降级为不注入
    rag.WithOnRetrieve(func(ctx context.Context, q string, docs []rag.Document) { saveSources(ctx, docs) }))
r.ContextProvs = append(r.ContextProvs, p)
// 回答后:for _, n := range rag.Cited(resp.Content) { ... 第 n 条出处 ... }
```

`WithoutAutoInject()` 只提供检索工具,由模型决定何时检索。`WithMinScore` 依赖检索源填 `Score`
(`memory.Item.Score`;`contrib/memoryvector` 会写入向量相关度;Score 为 0 视为未提供,不过滤)。
`Runner.Continue` 会挂回本轮 ContextProvider 注入的工具:同进程保留闭包状态(引用编号连续),
跨进程会重新 `Invoking` 只取工具、不重复注入消息。

### 中途插话 + Hooks

```go
mailbox := agent.NewMailbox(8)
r := &agent.Runner{
    Client: cli, Tools: tools, Mailbox: mailbox,
    Hooks: agent.Hooks{
        BeforeModel: func(ctx context.Context, step int, req *llm.Request) error { return nil },
        AfterTool:   func(ctx context.Context, step int, tc llm.ToolCall, result *string) error { return nil },
    },
}
mailbox.Steer("先别删文件,只列出来") // 下一轮 Generate 前注入为 user 消息
mailbox.Inject("用户刚切换到只读模式")  // 只随下一次模型调用发送
mailbox.InjectPersistent("当前分支:main") // 每次调用都发送,直到 ClearPersistent
for ev, err := range r.Run(ctx, req) { /* EventSteer 可见插话 */ }
```

`Inject` / `InjectPersistent` 的内容用 `<system-reminder>` 包裹放在**请求末尾**(末条是 user 消息时并入,
否则追加一条 user 消息),不改 `System`,也不写入对话历史。provider 的前缀缓存从请求头部匹配,
动态内容放在末尾只多花它自己的 token,不会让前面的历史缓存失效。

### 文本补丁审批（`patchtool`）

`patchtool.New(repo)` 返回 `apply_patch` 工具，加入 `Runner.Tools` 即可使用。模型通过
`{"files":[{"path":"notes.txt","before":"旧文本\n","after":"新文本\n"}]}` 提交修改。
创建时将 `before` 设为 `null`，删除时将 `after` 设为 `null`。目录须已存在，路径使用 `/` 分隔。
每次调用最多处理 32 个普通文本文件，输入上限为 1 MiB。

工具逐次审批。暂停事件的 `Requirement.Preview` 提供统一 diff，UI/checkpoint 事件使用
`preview` 字段。无效补丁会提供 `PreviewError`（UI 字段 `preview_error`）。
调用方展示预览后，用 `Continue` 提交对应 ID 的 `Resolution`。同步脚本可以使用
`agent.SyncHITLRequirements` 读取完整审批信息。批准后，工具重新核对预览和源文件内容。
文件逐个替换，普通执行错误会尝试回滚已经完成的文件操作。

### shell 命令策略与会话级授权

`PolicyConfig.PrefixRules` 按参数匹配命令前缀，支持 `allow`、`prompt` 和 `forbidden`，
优先级从高到低是 `forbidden`、`prompt`、`allow`。原有正则规则继续可用。
`Match` 和 `NotMatch` 在创建策略时检查规则示例。

```go
policy, err := shelltool.NewPolicy(shelltool.PolicyConfig{
    PrefixRules: []shelltool.PrefixRule{
        {Prefix: []string{"git", "status"}, Decision: shelltool.PrefixAllow,
            Match: []string{"git status --short"}, NotMatch: []string{"git status-extra"}},
        {Prefix: []string{"git", "push"}, Decision: shelltool.PrefixPrompt},
    },
})
// 检查 err 后，把 policy 传给 shelltool.Config.Policy。
```

默认使用 `sh -c` 时，静态 `allow` 规则可放行明确匹配的命令。调用方可显式设置
`Config.Permission: agent.PermitAsk` 来保留人工审批。命令替换、变量展开和重定向等
复杂语法需要由原有策略和工具权限决定。需要操作系统隔离时，把
[`contrib/llmsandbox`](../llmsandbox) 创建的执行器设为 `Config.Sandbox`。

`agent.WithApprovalSession(ctx, id)` 为 `Run` 和 `Continue` 指定会话。
`session.Manager` 会自动传入会话 ID，单会话 Runner 也可直接配置 `Runner.SessionID`。
审批方可提交 `Resolution{ID: id, Approved: true, ForSession: true}`，授权该会话内相同的工具调用。
给 shell 审批额外提供 `CommandPrefix: []string{"go", "test"}`，即可扩展至匹配该参数前缀的
单条字面命令。授权保存在 Runner 内存中，可用 `ClearSessionApprovals` 撤销。

### 后台 shell 任务(`shelltool.Jobs`)

构建、测试、开发服务器这类耗时命令不必阻塞一步工具调用:`shell_start` 立即返回 `job_id`,
之后用 `shell_poll`(增量读新输出)、`shell_tail`(看最近 N 字节)、`shell_wait`(单次最多等 `MaxWait`,默认 25s,超时也返回当前状态)、
`shell_kill`、`shell_list` 跟进。命令同样过 `Policy` 预检,`shell_start` 沿用 `Config.Permission`(默认 Ask),其余工具只读或只影响自己启动的任务。

```go
jobs := shelltool.NewJobs(shelltool.JobsConfig{
    Config:     shelltool.Config{WorkDir: repo, Policy: policy},
    MaxRuntime: 30 * time.Minute, // 0 表示不限
})
defer jobs.Close() // 杀掉仍在运行的任务并等待退出
r := &agent.Runner{Client: cli, Tools: jobs.Tools()}
```

每个任务只保留最近 `BufferBytes`(默认 1 MiB)输出,被挤掉的字节数在 `dropped_bytes` 里;单次读取上限是 `MaxOutput`。
同时运行最多 `MaxJobs`(默认 8)个,已结束的任务保留最近 `KeepFinished`(默认 32)个。
Unix 宿主执行使用独立进程组，kill、超时和 `Close` 会终止组内进程。配置 `Sandbox` 时，
由执行器负责取消和回收任务。

**环境探测**:`shelltool.NewEnvProvider(cfg)` 是一个 `ContextProvider`,首次运行时探测操作系统与发行版、shell、
工作目录和常用命令(`DefaultProbeCommands`:git、go、node、python3、docker、kubectl…)的版本,缓存后每轮追加到
`req.System`,让模型按本机实际环境写命令、不去用没装的工具。命令不经 shell 直接执行,单条默认 2s 超时;
装了新工具后调 `Refresh()`。只要数据时用 `shelltool.Probe(ctx, cfg)`。

```go
r := &agent.Runner{Client: cli, Tools: []agent.Tool{shelltool.New(cfg)},
    ContextProvs: []agent.ContextProvider{shelltool.NewEnvProvider(shelltool.ProbeConfig{WorkDir: repo})}}
```

### 持久信箱(`llm/agent/inbox`)

agent 之间的异步消息:先写进 `inbox.Store` 再投递,只有接收方**一轮成功结束(Done)**后才记为已送达,
暂停或出错的轮次不记回执,消息会再次出现(at-least-once)。模型每轮看到的是有界摘要(发件人、主题、大小、正文摘录),
用工具 `message_read` 读全文、`message_complete` 标记完成、`message_defer` 延后、`message_send` / `message_list` 发信和查看。

| 投递类别 | 接收方运行中 | 接收方空闲 |
|---|---|---|
| `steer` | 下一次模型调用前追加摘要 | `Worker` 唤起一轮 |
| `queued`(默认) | 不打断 | `Worker` 单独唤起一轮 |
| `next_turn` | 不打断 | 不唤起,等下次因别的原因运行 |

```go
import "github.com/rushteam/beauty/contrib/llm/agent/inbox"

store := inbox.NewMemoryStore() // 进程内;跨进程/重启需实现 inbox.Store
p := &inbox.Provider{Box: &inbox.Box{Store: store, Owner: "reviewer"}}
r := &agent.Runner{
    Client:      cli,
    Middlewares: []agent.AgentMiddleware{p.Middleware()}, // 每轮摘要 + 注入 message_* 工具 + 回执
    Hooks:       agent.Hooks{BeforeModel: p.BeforeModel},  // 运行中的 steer
}
w := &inbox.Worker{Provider: p, Agent: r, Request: llm.Request{Model: "gpt-4o"}}
app := beauty.New(beauty.WithService(w)) // Worker 满足 beauty.Service
```

消息状态 `pending → delivered → done`。每条消息有 `Revision`:发件人用同一 `Key` 替换未送达的消息、
或接收方 `Defer` 时加 1,`Complete`/`Defer` 必须带当前修订,过期操作返回 `ErrStale`;`Complete` 多条时原子生效。
`Box` 默认限制:正文 16 KiB、发给同一接收方的未完成消息 20 条、10 秒内最多发 30 条(进程内计数)、不能发给自己;
`Authorize` 可做收发方授权。`Worker` 发现唤起它的消息一条都没推进(运行失败或模型没处理)时指数退避,上限 `MaxBackoff`。
`Store` 只需 `Insert/Get/List/Apply`,其中 `Apply` 是按 `Version` 的原子批量条件写;实现可选的 `Notifier` 后 Worker 不必轮询。
`Continue` 恢复的运行不经过中间件,暂停前展示过的消息会在之后的轮次再出现一次。

## Agent Skills(`llm/agent/skills`)

在 agent 循环之上实现 **Agent Skills**(与 Claude Code 的 `SKILL.md` 同规范):一个技能 =
一个目录(`SKILL.md` + 可选 `scripts/`、`references/`)。加载后以**渐进式披露**接入 `Runner`——
系统提示只放技能名录,模型命中任务时才按需拉全文/读引用/跑脚本。

```go
import "github.com/rushteam/beauty/contrib/llm/agent/skills"

sk, _ := skills.Load(skills.LocalSkills{Dir: "./skills"})
r := &agent.Runner{Client: cli, Tools: sk.Tools()} // 元工具:instructions/reference/script(+ run_skill_script)
out := agent.CollectOutcome(r.Run(ctx, llm.Request{Model: "gpt-4o", System: sk.SystemPrompt(),
    Messages: []llm.Message{{Role: llm.User, Content: "..."}}}))
resp, _ := out.Final()
```

脚本执行默认关闭(只读),`sk.EnableExec(30*time.Second)` 开启 `run_skill_script`,默认每次执行需审批
(`WithExecPermission` 调整);文件访问带路径穿越防护。
详见 [`llm/agent/skills`](agent/skills)。

## Prompt 组装协议(`llm/prompt`)

把散落在各层(人设、技能目录、规划指令、会话摘要、RAG 上下文、护栏…)的 prompt 片段统一声明为
**Slot**,由 `Assembler` 按 `Position→Priority` 规则组装成最终的 `llm.Request`。

```go
import "github.com/rushteam/beauty/contrib/llm/prompt"

asm := prompt.New(
    prompt.SystemSlot("persona", 0, "你是一个专业助手"),
    prompt.SystemSlot("skills", 50, "").Dynamic(func(prompt.Context) string { return sk.SystemPrompt() }),
    prompt.SystemSlot("planner", 100, reactInstr).When(func(ctx prompt.Context) bool { return ctx.Step == 1 }),
    prompt.AfterSlot("rag", llm.System, 0, "").Dynamic(ragLookup).WithMaxTokens(2000),
    prompt.AfterSlot("guardrail", llm.System, 10, "不要泄露内部信息"),
)
asm.SystemBudget = 4000  // System slot 合计 token 上限

runner := &agent.Runner{
    Client: cli,
    Hooks:  agent.Hooks{BeforeModel: prompt.ChainHooks(myLogger, asm.Hook())},
}
```

### 四个 Position

| Position | 放置位置 | 典型用途 |
|---|---|---|
| `System` | 合并进 `Request.System` | 人设、技能目录、规划指令、摘要 |
| `Before` | 消息列表最前面 | 历史前置上下文 |
| `After` | 最后一条 user 消息之前 | RAG 结果、护栏指令 |
| `Chat` | 按 `Depth` 从末尾往上插入 | 实时插话、微调 |

## 护栏(guardrails)

### 输入护栏

`Guard` 与其它中间件同构,叠在任意 client 外;被 `Runner` 使用时,工具循环里**每个模型回合都会先过检查**。

```go
safe := llm.Guard(cli,
    llm.PromptInjection(),   // 越狱/注入措辞
    llm.PII(),               // 邮箱/卡号/手机号
    llm.MaxInputLen(4000),   // 输入长度上限
)
```

### 输出护栏

```go
safe := llm.GuardOutput(cli,
    llm.Toxic(),             // 有害/拒绝词表
    llm.MaxOutputLen(8000),  // 输出长度上限
    llm.OutputRegexp("no_code", regexp.MustCompile(`(?i)rm\s+-rf`)),
)
```

## 多模态(Vision)

```go
resp, _ := cli.Generate(ctx, llm.Request{
    Model: "gpt-4o",
    Messages: []llm.Message{{Role: llm.User, Parts: []llm.Part{
        {Type: llm.PartText, Text: "这张图片里有什么?"},
        {Type: llm.PartImage, ImageURL: "https://example.com/cat.jpg", Detail: "high"},
    }}},
})
```

## Structured Output (JSON mode)

```go
resp, _ := cli.Generate(ctx, llm.Request{
    Model: "gpt-4o",
    Messages: []llm.Message{{Role: llm.User, Content: "列出3种水果"}},
    ResponseFormat: &llm.ResponseFormat{
        Type: "json_schema",
        JSONSchema: &llm.JSONSchema{
            Name: "fruits",
            Schema: json.RawMessage(`{"type":"object","properties":{"fruits":{"type":"array","items":{"type":"string"}}},"required":["fruits"]}`),
            Strict: true,
        },
    },
})
```

## Token 预算

```go
bc := llm.Budget(cli, 100000) // 10 万 token 上限
r := &agent.Runner{Client: bc, ...}
// bc.Used() / bc.Remaining() / bc.Reset()
```

## 响应缓存

```go
store := llm.NewMemoryCacheStore(1024) // 最多 1024 条;或自实现 CacheStore 接 Redis
cc := llm.Cache(cli, store,
    llm.WithCacheTTL(30*time.Minute),
    llm.WithCacheFilter(func(r llm.Request) bool { return true }),
)
r := &agent.Runner{Client: cc, ...}
fmt.Println(cc.Stats()) // {Hits: 12, Misses: 3}
```

## Chat Template / Instruct 格式(`llm/instruct`)

本地模型(Llama、Mistral、Qwen 等)各有不同的 chat template 格式。

```go
import (
    "github.com/rushteam/beauty/contrib/llm/openai"
    "github.com/rushteam/beauty/contrib/llm/instruct"
)

// 走 /v1/completions 端点,用 Llama 3 chat template 格式化
cli := openai.New(key,
    openai.WithBaseURL("http://localhost:8080/v1"),
    openai.WithCompletionMode(&instruct.Llama3),
)
```

内置模板:

| 模板 | 适用模型 | 格式示例 |
|---|---|---|
| `instruct.ChatML` | Qwen、Yi、通用 fine-tune | `<\|im_start\|>system\n...<\|im_end\|>` |
| `instruct.Llama3` | Meta Llama 3/3.1/3.2 | `<\|begin_of_text\|><\|start_header_id\|>system...` |
| `instruct.Mistral` | Mistral / Mixtral | `<s>[INST] ... [/INST]` |
| `instruct.Alpaca` | Stanford Alpaca / Vicuna | `### System:\n...\n### Instruction:\n...` |
| `instruct.Gemma` | Google Gemma | `<start_of_turn>user\n[System: ...]...` |

## 多厂商适配

**大部分厂商提供 OpenAI 兼容端点,换 `WithBaseURL` 即用同一 `openai` provider,无需专门适配:**

```go
openai.New(key, openai.WithBaseURL(openai.BaseURLZhipu))     // 智谱 GLM
openai.New(key, openai.WithBaseURL(openai.BaseURLMoonshot))  // Kimi / 月之暗面
openai.New(key, openai.WithBaseURL(openai.BaseURLMiniMax))   // MiniMax
openai.New(key, openai.WithBaseURL(openai.BaseURLDashScope)) // 阿里通义千问(compatible-mode)
openai.New(key, openai.WithBaseURL(openai.BaseURLDeepSeek))  // DeepSeek
```

| 厂商 | 接法 |
|---|---|
| OpenAI / 智谱 / Kimi / MiniMax / 通义千问 / DeepSeek / 兼容网关 | `openai.New(key, WithBaseURL(...))` |
| **Azure OpenAI** | `openai.NewAzure(endpoint, deployment, apiVersion, key)` |
| **Anthropic** | `anthropic.New(key)`(原生 Messages API) |
| **AWS Bedrock** | `bedrock.New(region)`(SigV4 + event-stream;Claude / Titan / Llama / Mistral) |

## AWS Bedrock(`llm/bedrock`)

一个 `bedrock.New(region)` 客户端即可跨四个模型家族——按 `Request.Model` 的 id 前缀自动选 codec。

```go
import "github.com/rushteam/beauty/contrib/llm/bedrock"

cli := bedrock.New("us-east-1")
resp, _ := cli.Generate(ctx, llm.Request{
    Model:    "anthropic.claude-3-5-sonnet-20241022-v2:0",
    System:   "You are concise.",
    Messages: []llm.Message{{Role: llm.User, Content: "hello"}},
})
```

## 边界

prompt 工程、模型选择、温度、成本换算表、选哪些工具/护栏规则、要不要人工审批都是 policy;
配 [`contrib/vector`](../vector) 的 `Embedder` 即可搭 RAG;
配 [`contrib/mcp`](../mcp) 把远程工具接进 `agent.Runner`。单测用 httptest 打桩(Generate/Stream/
Embed/Fallback/Metered/工具往返/护栏)+ 假 Client 驱动 Runner,不需真实 API key。
