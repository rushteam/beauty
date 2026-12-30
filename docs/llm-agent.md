# LLM 与 Agent

Agent 和 LLM 全部在 `contrib/`，核心模块不包含它们，`go build ./...` 也不会编译这些模块。
`contrib/llm` 是零依赖的模型客户端，`llm/agent` 是工具循环和编排运行时，外围模块负责持久化、服务生命周期和协议接入。

各层是独立 Go 模块。`llm` 不依赖 beauty 核心，也不依赖 MCP 或 WASM；胶水模块才把它们接在一起。
prompt、模型、温度、成本、选哪些工具和护栏留给调用方。本篇只画机制和数据流。
包级 API 见 [contrib/llm README](../contrib/llm/README.md)。

## 先选执行方式

| 任务 | 建议入口 | 谁决定下一步 |
|---|---|---|
| 摘要、结构化抽取、单次检索问答 | `llm.Client` | 调用方 |
| 已知步骤、分类转派、审批、并发检查 | `Chain`、`Router`、`Parallel`、`workflow` | 代码定义路径和关口 |
| 工具探索、动态拆分子任务 | `Runner`、`Orchestrator` | 模型或规划函数在允许范围内选择 |

用 [离线评测](../contrib/llm/agent/eval/suite_test.go) 比较同一批任务的成功率、返工、工具选择、用量和耗时，再决定是否增加步骤。[工作流示例](../contrib/llm/agent/example_test.go) 可独立运行。

## 数据流

请求自上而下进入 Agent，模型与工具的结果再沿原路返回。

```mermaid
flowchart TB
    User["调用方 / 前端 / 其他 Agent"]

    User --> Entry["协议入口<br/>HTTP · SSE · MQ · A2A · AG-UI · MCP"]
    Entry --> Agent["Agent 服务<br/>llmservice"]
    Agent --> Loop["Runner 工具循环<br/>编排 · 审批 · 检查点"]

    Loop --> Ctx["上下文<br/>历史 · 技能 · RAG"]
    Loop --> Tools["工具<br/>本地 · MCP · WASM · Shell"]
    Loop --> Model["LLM 客户端<br/>护栏 · 重试 · 切换 · 缓存"]
    Model --> Providers["模型厂商<br/>OpenAI · Anthropic · Gemini · Bedrock"]

    Ctx --> Loop
    Tools --> Loop
    Providers --> Model
    Model --> Loop
    Loop --> Agent
    Agent --> Entry
    Entry --> User
```

可以直接把 `agent.Agent` 嵌进自己的进程，不经过 `llmservice`。`llmservice` 只是把它包成 `beauty.Service`，跟 HTTP / gRPC 共用同一套启停顺序。

## 分层

```text
协议接入    a2a · agui · mcp / mcpagent · wasmagent
服务化      llmservice（worker / SSE / MQ / 分布式锁）
记忆与观测  llmsession · llmcheckpoint · vector · memoryvector · otelllm
Agent 运行时  llm/agent（循环、编排、技能、会话、审批）
模型客户端  llm（Client / Embedder / 中间件 / 多厂商）
```

| 层 | 模块 | 职责 |
|---|---|---|
| 模型客户端 | `contrib/llm` | `Generate` / `Stream`、embedding、工具调用、厂商适配、调用中间件 |
| Agent 运行时 | `contrib/llm/agent` | 模型⇄工具循环、审批暂停、上下文、多 Agent 编排 |
| 记忆与观测 | `llmsession` · `llmcheckpoint` · `vector` · `memoryvector` · `otelllm` | 会话与检查点落盘、语义检索、GenAI trace |
| 服务化 | `contrib/llmservice` | worker 池、SSE、MQ 消费、按 `run_id` 互斥续跑 |
| 协议 | `a2a` · `agui` · `mcp` · `mcpagent` · `wasmagent` | Agent 互调、前端事件流、远程工具、wasm 沙箱 |

## 模型客户端

统一接口是 `Client`：`Generate` 一次返回，`Stream` 用 `iter.Seq2` 推增量。其上还有 `Embedder`。文生图、图编辑、TTS 目前只在 OpenAI provider 上。

请求侧覆盖工具调用、JSON Schema 结构化输出、文本加图片、厂商已托管文件的 `file_id`、extended thinking / reasoning，以及 Anthropic 的 prompt cache 标记。OpenAI 的 prompt cache 读写记进 `Usage`。

| 接法 | 覆盖 |
|---|---|
| `openai` + `WithBaseURL` | OpenAI、Azure、智谱、Kimi、MiniMax、通义、DeepSeek 及兼容网关 |
| `instruct` | 本地模型走 `/v1/completions`：ChatML、Llama 3、Mistral、Alpaca、Gemma |
| `anthropic` | 原生 Messages API |
| `gemini` | Generative Language API；API Key 或 OAuth（Vertex） |
| `bedrock` | SigV4；按模型 id 前缀选 Claude / Titan / Llama / Mistral |

装饰器叠在任意 `Client` 上，agent 循环里的每一次模型调用都会经过它们：`Fallback`、`Retry`（流已经开始产出则不再重试）、`StallTimeout`（流式空闲超时）、`Metered`、`Budget`、输入/输出 `Guard`、`Cache`。

`Budget` 是单个 client 的累计上限。要做 run ⊂ session ⊂ 租户 这类层级限额，用 `llm.NewBudgetPool(name, max)` 建树，再 `llm.WithBudgetPool(client, node)` 包一层：一次调用同时计入所有祖先，任一层耗尽都会在发起前拒绝，错误文本带出是哪一层。

`llm/prompt` 把人设、技能目录、规划指令、RAG、护栏声明成 Slot，按位置和优先级在每次模型调用前组装进 `Request`。

经 Higress 这类 AI 网关出站时，换 `WithBaseURL` 即可，见 [Higress AI 网关](higress-ai-gateway.md)。

## Agent 运行时

最小契约是同一个 `Agent` 接口：`Run` / `Continue` 返回事件流，`Info` 暴露名字和工具。`Runner`、`Chain`、`Team`、`Parallel`、`GroupChat`、`BestOfN`、`VerifyLoop` 都实现它，可以互相嵌套。

`Runner` 做工具循环，直到终态文本、步数上限（默认 8），或审批暂停。同轮多个 tool call 默认并行。未知工具或工具报错把错误文本喂回模型；连续全失败默认 3 轮熔断。事件有 token、discard、step、tool_start / tool_result、steer、paused、final、error，并带 `AgentName` 和触发来源。

循环内的机制：

- **审批**。工具权限是 Allow / Ask / Deny。Ask 时整轮工具原子暂停，调用方 `Continue` 带决议续跑。`SyncHITL` 可在进程内阻塞等人。另有 standing approval 和 `ToolPolicy`（与工具自身权限取更严的一侧，Deny 的工具不会广告给模型）。
- **Hooks**。整轮、单步模型、流式 chunk、工具前后都能改写请求、参数和结果。
- **Mailbox**。运行中可插入用户插话，或一次性 / 持久的上下文。上下文放在请求末尾而不是 System，避免让 provider 的前缀缓存失效。
- **持久信箱**。`inbox` 是 agent 之间的异步消息：先落 `Store` 再投递，接收方一轮成功结束才记回执（at-least-once）。投递分 steer（运行中插入）、queued（空闲时单独唤起一轮）、next_turn（不唤起）。模型只看有界摘要，按需 `message_read` 读全文、`message_complete` 完成；消息带修订号，过期的完成或延后会被拒绝。`Worker` 负责空闲唤起，没有进展时退避。
- **历史与上下文分离**。`HistoryProvider` 负责会话加载和落盘；`ContextProvider` 负责 RAG、Skills、`AGENTS.md`。消息带来源标记，避免历史被重复写入。
- **压缩与恢复**。工具参数 JSON 可修复。上下文压缩有滑动窗口、截断、工具结果压缩，以及需要再调模型的摘要。发给模型前会补上没有结果的工具调用。`Recovery` 处理上下文超长和输出 token 超限；可选在流式中途遇到临时错误时发 `EventDiscard` 作废已推送的 token 并整条重来。超大工具输出可用 `artifact.Offloader` 转存，模型只拿预览和引用，再按需分段读取或检索原文。
- **压缩停滞守卫**。`Runner.CompactionStallLimit`（默认 3）：连续多次压缩后上下文没有变小就返回 `compaction.ErrCompactionStalled`，避免压缩与工具循环互相抬高 token。压缩后变小则计数清零；内容没变不计数。
- **输出 Schema 校验**。设 `Runner.OutputSchema`（JSON Schema 子集）后，终态文本会被校验；不合格时把错误作为用户消息回灌，最多重试 `OutputRetries` 次（默认 2，负数关闭），仍不合格返回 `agent.ErrOutputSchema`。代码块外的 ```json 包裹会先剥掉。
- **工具参数校验**。`Runner.ValidateToolArgs` 打开后，参数不过 `Tool.Def.Parameters` 时工具不会被调用，错误文本（带 JSON 路径）作为工具结果回给模型。
- **工具范围**。`ToolScope` 按步过滤可见工具。子 agent 可以用 `AgentAsTool` 包成父 agent 的一个工具，子 agent 暂停会冒泡到父级。
- **检查点**。暂停快照进 `RunStore`（默认进程内）。`Registry` 按 request id 跟踪运行中的调用，用于取消和查状态。

## 编排

简单场景用代码组合。条件分支、循环、扇出扇入用 `llm/agent/workflow`。

| 原语 | 行为 |
|---|---|
| `Chain` | 上一步终态文本作为下一步输入；任一步暂停则整链暂停 |
| `Router` | 按请求选择注册分支，可配置未知分类的回退目标 |
| `Orchestrator` | 每次生成子任务，按 worker 名分派、限制并发、按计划顺序合并 |
| `Team` | 成员在文本里写 `HANDOFF: <名> <输入>` 移交；有次数上限和打转检测 |
| `Parallel` | 不同 Agent 并发跑同一请求，再用 Combiner 合并 |
| `BestOfN` | 同一 Agent 跑 N 次，默认取最长，可用 VoteSelector 要求投票共识 |
| `VerifyLoop` | 逐轮反馈和校验，Strict 模式耗尽后报错，默认返回末稿并标记验收结果 |
| `GroupChat` | 每轮选一个发言者并广播历史；默认轮询，选择和终止可换成自己的函数 |
| `workflow` | Agent / LLM / 条件 / 变换节点，直连、条件边、扇出扇入，带检查点 |

`ReActPlanner` 是可选的规划接缝：注入规划指令，并把 `FINAL ANSWER:` 之后的文本收成干净答复。

## 记忆、技能与执行

- **会话**。`session.Manager` 包在任意 `Agent` 外，持久化多轮历史，超长时滚动摘要。摘要可按输入 token 预算只折完整前缀，内容块里的文字也会计入。每次 run 单独成行，可按游标分页；token 合计写在 run 和会话上。内存和 JSON 文件在 llm 模块内；SQLite / Redis 在 `contrib/llmsession`。
- **长期记忆**。`memory_add` / `memory_search` / `memory_delete`。默认子串检索；`memoryvector` 用 Embedder + `vector.Store` 做语义检索。`vector` 自带内存余弦检索。
- **Skills**。按 `SKILL.md` 规范，系统提示只放名录，模型按需拉全文、读引用、跑脚本。脚本默认关闭；打开后是本地进程，路径有穿越防护。`wasmagent` 可以把执行器换成 wasm 沙箱，或把 wasm 模块直接当成 `agent.Tool`。
- **AGENTS.md**。从工作目录向上收集，按「仓库根 → 当前目录」拼进系统提示。
- **Todo**。`harness/todo` 提供待办工具，作为 `ContextProvider` 注入。
- **Shell**。`shelltool` 带允许/拒绝列表和输出截断；默认权限是 Ask。命令先按 `&&`、`|`、`;` 等拆成子命令，每个子命令都命中允许列表才放行；含命令替换、子 shell 或写文件重定向的命令不会被允许列表放行。`DefaultDeny` 可切成纯白名单。耗时命令可用 `shelltool.Jobs` 后台运行：`shell_start` 立即返回任务号，再用 poll / tail / wait / kill / list 跟进；每个任务只留最近 1 MiB 输出，最多 8 个并发，kill 和 `Close` 会结束整个进程组。

## 协议与服务化

| 模块 | 数据从哪进、到哪出 |
|---|---|
| `llmservice` | HTTP / MQ 任务 → `Agent.Run`；SSE 把事件流推出。停机时取消进行中的 Run 并刷检查点。审批续跑按 `run_id` 加锁。 |
| `mcp` / `mcpagent` | 本服务把能力暴露成 MCP 工具；客户端把远程工具桥成 `agent.Tool`，结果文本喂回模型。工具多时用 `Catalog` 只给模型 `mcp_search` / `mcp_describe` / `mcp_call` 三个元工具，按需发现。 |
| `a2a` | 本地 `StreamAgent` 暴露成 A2A HTTP；远程 A2A agent 包装回 `agent.Agent`，继续参与 Chain / Team。token、工具结果、HITL 暂停有协议映射。 |
| `agui` | POST `RunAgentInput`，响应为 SSE（`TEXT_MESSAGE_*` / `TOOL_CALL_*` 等）。同一 thread 的 `state` 第一次发快照，之后只发 JSON Patch 差量。协议没有 Continue，审批续跑用追加用户消息模拟。 |

可运行示例：[agentservice](../examples/agentservice)（护栏、工具循环、技能、审批、会话、SSE，默认可离线 stub）、[llm-httpui](../examples/llm-httpui)。

## 可观测

`contrib/llm` 的 `Metered` 只把用量和延迟交给回调，不绑 OpenTelemetry SDK。`contrib/otelllm` 按 GenAI 语义约定打 span 和指标，并给 agent 循环建 run tree，可接到 Jaeger、Tempo、Langfuse、LangSmith。`llm/agent` 里的 `OTelMiddleware` 同样通过回调注入，避免把 SDK 依赖带进 llm 模块。日志脱敏在 `llm/agent/redact`。

## 当前边界

- 向量库只有内存实现。接 pgvector / Qdrant 时实现 `vector.Store`。
- `AgentAsTool` 暂停后续跑的回调在进程内存里，不进 `RunStore`。父进程重启后，子 run 的 Continue 接不回去。
- `eval.Suite` 提供离线对照，业务用例与验收标准由调用方提供。回调内部的模型用量通过 `llm.Metered` 记录。
- `Router`、`Orchestrator` 的暂停映射仅在原实例中保留，续跑直接使用各分支返回的审批 ID。
- 群聊发言人默认轮询。要让模型选下一个发言者，实现 `GroupChatManager.SelectNextAgent`。
- 图片生成、编辑、语音只在 OpenAI provider 上。Gemini / Anthropic / Bedrock 覆盖对话、流式和工具调用（及部分 embedding）。

## 生产装配

内存实现都可用于测试、开发和单副本，但不是“接上副本数就自动生产化”。生产状态按下面的接口替换：

| 状态 | 默认 | 多副本生产要求 | 现成适配 |
|---|---|---|---|
| 暂停 run / 回放 | `MemoryRunStore` | `RunStore` + 原子 `RunCoordinator` lease | `contrib/llmcheckpoint` SQLite / Redis |
| 异步结果 | `MemoryContinuationStore` | `VersionedContinuationStore` 条件写 + TTL | 使用方 Redis / SQL 实现 |
| 会话 / token ledger | `session.MemoryStore` | 持久 Store；同 session 串行或 CAS | `contrib/llmsession` SQLite / Redis |
| AG-UI 状态差量 | `MemoryStateStore` | `StateStore` 原子 CAS | 使用方 Redis / SQL 实现 |
| 长期记忆 | 内存向量暴力检索 | 持久向量库、索引和备份 | 实现 `vector.Store` |

`RunCoordinator` 只串行同一 `runID` 的恢复；它不能让外部工具调用自动变成 exactly-once。工具、扣款和写库仍需要幂等键、
事务或 Outbox。SQLite 适合单实例/单持久卷；Redis 使用独立 key 前缀、TTL、持久化和 HA。所有生产 Store 的故障策略
应由业务明确：审批、扣款和权限通常 fail-closed，缓存类状态才适合降级。
