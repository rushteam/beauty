# Changelog

本文件记录 Beauty 框架与配套工具链（`tools/`）的重要变更。

格式参考 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)，
提交遵循 [约定式提交](https://www.conventionalcommits.org/zh-hans/)。
框架使用语义化版本，`Unreleased` 记录尚未发版的变更。`tools` 单独维护语义化版本
（见 [tools/README.md](tools/README.md) 的更新日志）。

## [Unreleased]

### Added

- **遥测接入**：应用可显式导入 `pkg/service/telemetry/beautyotel`，用 `beautyotel.WithTrace` 和 `beautyotel.WithMetric` 将遥测组件接入 Beauty 生命周期。

### Changed

- **gRPC 适配包（不兼容变更）**：熔断的 gRPC 拦截器与错误辅助函数移到 `pkg/middleware/circuitbreaker/grpc`（`grpccircuitbreaker`），统一错误的 gRPC 转换与拦截器移到 `pkg/api/errors/grpc`（`grpcerrors`）。函数名和参数照旧，调用方需更新 import 和包前缀。HTTP 调用方式保持不变。
- **遥测 API（不兼容变更）**：用 `beautyotel.WithTrace` 和 `beautyotel.WithMetric` 替换 `beauty.WithTrace` 和 `beauty.WithMetric`，也可以通过 `beauty.WithComponent` 直接接入遥测组件。在应用入口创建 OTLP 或 stdout exporter，通过 `telemetry.WithTraceExporter` 注入 trace exporter，或先用 `sdkmetric.NewPeriodicReader` 包装指标 exporter 再交给 `telemetry.WithMetricReader`。运行时指标仍由 `NewMetricComponent` 默认开启。`telemetry.NewTracer` 和 `telemetry.NewMetric` 保留为兼容入口。
- **gRPC API（不兼容变更）**：用 `beauty.WithService(grpcserver.New(addr, register, opts...))` 替换 `beauty.WithGrpcServer(addr, register, opts...)`。这样仅导入 `beauty` 的应用按需选择 gRPC。

### Fixed

- 修复并发调用 `telemetry.Meter` 和 `telemetry.SpanFromContext` 时的首次初始化竞争。
- Web、gRPC 和 Cron 脚手架支持省略注册中心配置，`beauty add contrib` 目录补齐 `llmsandbox`。

### 迁移指南

#### 应用入口

| 旧调用 | 新调用 | 需要导入 |
| --- | --- | --- |
| `beauty.WithGrpcServer(addr, register, opts...)` | `beauty.WithService(grpcserver.New(addr, register, opts...))` | `github.com/rushteam/beauty/pkg/service/grpcserver` |
| `beauty.WithTrace(traceOpts...)` | `beautyotel.WithTrace(traceOpts...)` | `github.com/rushteam/beauty/pkg/service/telemetry/beautyotel` |
| `beauty.WithMetric(metricOpts...)` | `beautyotel.WithMetric(metricOpts...)` | `github.com/rushteam/beauty/pkg/service/telemetry/beautyotel` |

迁移 gRPC 时，可以把原来的注册回调和 `grpcserver.Option` 原样传给 `grpcserver.New`。
遥测也可以直接用 `beauty.WithComponent(telemetry.NewTraceComponent(...))` 和
`beauty.WithComponent(telemetry.NewMetricComponent(...))` 接入。已有的
`telemetry.NewTracer` 和 `telemetry.NewMetric` 仍可使用。

#### 遥测导出器

在应用启动代码中创建所用的导出器并处理 `New` 返回的错误。原有 OTLP 选项可以继续传给对应的
OpenTelemetry 构造函数，也可以继续使用 `OTEL_EXPORTER_OTLP_*` 环境变量。

| 移除的 `telemetry` 便捷函数 | 调用的 OpenTelemetry 构造函数 |
| --- | --- |
| `WithTraceOTLPGRPCExporter` | `otlptracegrpc.New(ctx, opts...)`，包 `go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc` |
| `WithTraceOTLPHTTPExporter` | `otlptracehttp.New(ctx, opts...)`，包 `go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp` |
| `WithTraceStdoutExporter` | `stdouttrace.New(stdouttrace.WithPrettyPrint())`，包 `go.opentelemetry.io/otel/exporters/stdout/stdouttrace` |
| `WithMetricOTLPGRPCReader` | `otlpmetricgrpc.New(ctx, opts...)`，包 `go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc` |
| `WithMetricOTLPHTTPReader` | `otlpmetrichttp.New(ctx, opts...)`，包 `go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp` |
| `WithMetricStdoutReader` | `stdoutmetric.New(stdoutmetric.WithPrettyPrint())`，包 `go.opentelemetry.io/otel/exporters/stdout/stdoutmetric` |

- **Trace** 导出器通过 `telemetry.WithTraceExporter(traceExporter)` 传给 `beautyotel.WithTrace`。旧 stdout 入口会采样所有 span，如需保留该行为，同时传入 `telemetry.WithTraceSampler(sdktrace.AlwaysSample())`，其中 `sdktrace` 是 `go.opentelemetry.io/otel/sdk/trace` 的别名。
- **Metric** 导出器先用 `sdkmetric.NewPeriodicReader(metricExporter)` 包装成 reader，再通过 `telemetry.WithMetricReader(reader)` 传给 `beautyotel.WithMetric`，其中 `sdkmetric` 是 `go.opentelemetry.io/otel/sdk/metric` 的别名。旧 stdout 入口每 5 秒上报，迁移时可在创建 reader 时传入 `sdkmetric.WithInterval(5*time.Second)`。

完整接入代码见 [OTLP/gRPC 示例](examples/observability/main.go)和 [OTLP/HTTP 指标示例](examples/webrtc-voice-room/main.go)。

## [1.26.0] - 2026-12-31

### Added

- `pkg/game/questlog` 新增单轮 `Evaluate` 和自动结转的多轮 `EvaluateCycle`，支持外部进度试算和有序跨档记录。`Log.Snapshot`、`Restore`、`RestoreOwner` 支持保存与恢复任务状态，恢复不触发领取回调。
- `pkg/foundation/period` 新增日、周、月日历窗口，支持指定时区和周起始日。
- `App.ServicesReady()` 等待服务就绪和注册调用返回。启用 `WithServiceErrorPropagation(true)` 后，`App.Start` 在关停完成后返回首个服务或注册调用错误。
- SSE 新增 `WithLazyStart()`、`WithBeforeStartErrorHandler` 和 `WithStreamErrorHandler`，支持首写前返回 HTTP 错误与流内错误处理。默认仍立即发送响应头。
- `contrib/sqldb` 增加[事务内幂等回执](contrib/sqldb/example/receipt)和 [Outbox 中断重投测试](contrib/sqldb/example/outbox)。

### Fixed

- HTTP、gRPC、TCP 监听失败时不再关闭就绪通道，避免误注册。直接启动服务时需同时等待 `Start` 返回和 `Ready()` 信号。HTTP、gRPC 的 `Serve` 异常会传回服务的 `Start`。

## [1.8.0] - 2026-11-18

### Added

- **Markdown 即代码**。`contrib/mdrt` 监听受限方言的 spec,把路由、入参和例子下降成 jsvm 脚本并热切换。只有「行为」段交给 `llm.Client` 写函数体;例子不过则继续跑上一版。`example/llm` 用 OpenAI 兼容接口在开发模式里接上真实模型。生产可以只嵌入 `mdrt.Build` 的脚本,不必链接 mdrt 或 llm。

## [1.6.0] - 2026-11-04

### Added

- **Run 租约**。`RunCoordinator` 为同一 `runID` 的 `Continue` 提供可续约排他租约。内存、SQLite、Redis 检查点存储都实现该接口；未实现时保持单写者兼容。
- **异步结果版本**。`VersionedContinuationStore` 按版本条件更新，`ExpiringContinuationStore` 支持 TTL。旧 worker 不能覆盖新状态。
- **AG-UI 状态存储**。`StateStore` 用 `Load` + `CompareAndSwap` 保存 snapshot/delta 基线。多副本注入共享实现后，冲突会重读并重算补丁。

### Changed

- 内存会话、检查点、异步结果和 AG-UI 状态明确只用于开发、测试和单副本。生产装配、SQLite/Redis 适用范围和失败策略写在对应文档。

## [1.5.0] - 2026-11-04

### Added

- **支付渠道与外部身份**。`pkg/domain/billing` 按名称注册渠道，校验订单与方案、解析通知。`pkg/domain/identity` 按渠道登录、绑定和解绑外部身份；未绑定的登录返回 `UnboundError`。
- **多 Fleet**。`contrib/agones` 的 `Roster` 按名称和命名空间分配，名字不区分大小写。
- **会话 run**。每次 `Run` / `Continue` 记下顶层 run，子 run 挂在下面且不占分页名额。`RunsPage` 用 `Before` / `After` 做游标，并可按状态和时间过滤。token 用量写在 run 和会话上，续跑累加，不从被截断的消息回推。
- **AG-UI 状态**。同一 thread 第一次发 `STATE_SNAPSHOT`，之后只发非空的 `STATE_DELTA`；内容没变则不发。
- **摘要预算**。`Summarizer.MaxInputTokens` 只把放得下的完整前缀交给摘要模型。内容块里的文字也计入。
- **厂商文件引用**。`llm.Part.FileID` 表示已托管文件。OpenAI 发 `file.file_id`，Anthropic 发 `source.file_id`，Gemini 发 `fileData.fileUri`。同时有 URL 时用 FileID。
- **悬空工具调用**。发给模型前，给没有对应结果的 `tool_call` 补一条工具消息。`Runner.MissingToolResult` 可换成自己的正文。

### Changed

- **OpenAI 用量**。`prompt_tokens_details` 的缓存读、写记入 `Usage`。流式请求带 `include_usage`。
- **SQLite 会话**。`extra` 列保存 pending run、用量、run 列表和 metadata。旧库自动补列。

## [1.4.0] - 2026-11-01

### Added

- `pkg/messaging/stream`：`Hub[K, T]`——按 key 分组的 Broadcaster 注册表，首订阅懒建、末位自动回收。
- `pkg/messaging/stream`：`Bridge[K, T]`——本地扇出 + mq backplane 的分布式广播。`Publish` 只进 mq，
  mq 回调喂本地 Broadcaster；某 key 首个本地订阅者向 mq 订阅、末位退订；可插拔 `Codec`（内置 `JSON` / `Raw`），
  `TopicPrefix` 生成 topic。
- `pkg/infra/redis`：`PubSub`——Redis / Valkey Pub/Sub 实现 `mq.Publisher` + `mq.Subscriber`（扇出、at-most-once）。
  单连接多路复用、同 topic 引用计数订阅、`Subscribe` 等服务端确认后返回、每订阅独立缓冲（满则丢弃并计数）、
  Key / Headers 信封（均为空时负载即原文，可与非 beauty 客户端互通）。
- `pkg/transport/sse`：`Stream`——从任意 `(<-chan Event, cancel, error)` 事件源推送 SSE，配合 Hub / Bridge 做多房间。

## [1.2.2] - 2026-11-01

### Fixed
- **客户端 Watch 重订阅**:新增 `discover.WatchLoop`,gRPC resolver、`ServiceDiscoveryClient`、HTTP
  发现客户端统一使用:后端 `Watch` 提前返回时按指数退避(上限 8s)重订阅,此前 `ServiceDiscoveryClient`
  与 HTTP 客户端断连后不再更新实例列表。
- **空推送保护**:曾拿到过实例后,注册中心推送的空列表不再下发(保留上次地址并告警),避免注册中心抖动
  时客户端关闭全部连接;从未有实例时空列表照常下发以便快速失败。
- **SDK 客户端释放**:nacos / polaris 发现侧客户端改为按配置引用计数共享,最后一个使用方释放并闲置 90s
  后关闭(对齐 `http.Transport` 的 IdleConnTimeout 语义),修复 `grpc.NewClient("nacos://...")`
  等路径下 SDK 客户端及其 goroutine 永不释放的问题。
- **k8s**:同一 Registry 上多个调用方 Watch 同一服务时不再互相取消;通配 `Find` 不再把不同 namespace
  的同名 Service 端点混在一起;README 的 RBAC 示例改为实际需要的 `discovery.k8s.io/endpointslices`。
- **consul**:心跳上报失败时自动重新注册(agent 重启丢状态、心跳中断超过
  `DeregisterCriticalServiceAfter` 后实例此前会永久消失);注册后立即上报 passing,不再有最长 10s
  的不可见期;注销前等待心跳 goroutine 退出。`Watch` 在 index 回退时按规范重置,变更不再被静默丢弃。
- **HTTP 客户端**:先 5xx、后网络错误时不再返回 body 已关闭的响应;请求保留真实 `Content-Length`,
  不再被强制改为 chunked。
- **polaris**:支持 `Codec` / `CodecName`(`?codec=accept_all`)配置过滤策略,此前写死只接受
  `kind=grpc`,无法用于 HTTP 服务发现。
- **etcd**:`Watch` 传给 codec 的改为服务名(与 `Find` 一致),而非前缀路径;重试等待响应 `ctx`。
- **gRPC 发现客户端**:`Stop` / `Close` 不再被连接排空(默认 5s)拖住。

### Changed
- **gRPC 客户端**:去掉 10s 空闲超时,沿用 gRPC 默认 30 分钟,避免空闲后首个请求重新拉注册中心并握手;
  keepalive 不再在无活跃流时发 ping(gRPC 默认),兼容默认配置的第三方服务端。
- **k8s**:`Watch` 改为基于 informer:从上次 ResourceVersion 续订,不再每 30s 重放全部对象;事件只触发
  本地缓存刷新(不访问 API server),多个事件合并,结果未变化时不通知;`Find` 固定两次 List。
- **etcd**:同一 WatchResponse 内的事件合并为一次通知,无实际变化的事件不通知。
- **负载均衡选节点**:gRPC / HTTP 选节点热路径在无禁用节点、无熔断时免分配(约 700–900ns/7–9 次分配
  降至 35–95ns/1–2 次分配);HTTP 不重试时请求 body 直接透传,不再整读进内存。
- **nacos**:推送日志只记录数量,单实例过滤日志降为 Debug。

### Added
- `discover.ServiceInfo.Equal`、`bannednodes.Len`。

## [1.2.1] - 2026-10-30

### Fixed
- **`pkg/service/discover/nacos`**:修复 Nacos 服务发现的回调与 goroutine 泄漏。`Watch` 原先在
  `Subscribe` 注册回调后立即返回 `nil`,而上层 gRPC resolver（`pkg/client/grpcclient` `Resolver.Start`)
  将 `Watch` 视为长阻塞调用,误判为「异常断连」并按退避(稳态约 12.8s)不断重订阅,每次多挂一个 Nacos
  回调和一个 goroutine,直到连接关闭才释放;同时导致单次变更被重复触发多次回调。现改为订阅成功后阻塞到
  `ctx` 取消再 `Unsubscribe` 并返回 `ctx.Err()`,语义与 consul/etcd 的 `Watch` 对齐。

## [0.10.0] - 2026-09-26

### Changed
- **`contrib/kafka`**:底层从 segmentio/kafka-go 换为 **twmb/franz-go**,默认挂载官方 **kotel**
  OTel(publish/receive/process span + metrics)。`NewPublisher` 现返回 `(*Publisher, error)`;
  原 `WithBalancer`/`WithWriterTimeout` 改为 `WithPartitioner`/`WithProduceTimeout`/
  `WithClientOpts`。Kafka 场景用内置 kotel,不必再套 `pkg/messaging/mq/otelmq`。
- **CI**:contrib 矩阵补上此前漏掉的 `bun`、`console`、`modbus`、`mqtt`、`opcua`、`proxywasm`、
  `redisqueue`;`contrib/README.md` 补齐 `mqtt`/`modbus`/`opcua` 说明。

### Added
- **foundation 数据结构**:新增 4 个纯标准库、零依赖数据结构包 —
  **`pkg/foundation/filter`**(布隆 + 布谷鸟概率过滤器,缓存穿透防护/海量去重,Cuckoo 支持删除);
  **`pkg/foundation/skiplist`**(泛型有序跳表映射,期望 O(log n) 点查/插删 + 名次/范围查询,排行榜底座);
  **`pkg/foundation/actrie`**(Aho-Corasick 多模匹配,一次扫描匹配海量敏感词,含 rune 级归一化反绕过
  与携带元数据的泛型 `Dict[T]`);**`pkg/foundation/diff`**(LCS 差异计算与补丁应用,含基线漂移检测)。
  文档见 [data-structures](docs/data-structures.md) / [sensitive-words](docs/sensitive-words.md),
  示例 filter/skiplist/actrie/diff。全部 `-race` 单测通过。
- **expr**:新增 `pkg/api/expr`——轻量表达式求值器 / 规则引擎(纯 stdlib):把动态业务规则(风控、
  优惠叠加、动态打标签、灰度)抽成可配置表达式,`Compile` 成 AST 后并发复用求值。支持字面量/变量/
  嵌套 map 点号访问/算术/比较/短路逻辑/`in`/数组/函数调用。文档 [expr](docs/expr.md),示例 expr。
- **middleware/sensitive**:新增即插即用 HTTP 敏感词中间件——基于 `actrie`,支持拦截(403)与脱敏
  (打码后改写请求体)两种模式,可选扫描 query、大体保护、反绕过归一化、自定义 `OnBlocked` 审计;
  `sensitive.Block(words...)` / `sensitive.Mask(words...)` 一行接入。示例 sensitive-middleware。
- **tools**:`beauty doctor` 环境/项目自检(Go 版本、beauty 依赖、本地 replace、protobuf 工具链、
  gofmt;在 beauty 仓库内额外检查核心不依赖 contrib);`beauty add middleware`(HTTP 中间件骨架,
  `--grpc` 同时生成拦截器)、`beauty add connect`(buf 追加 connect-go 插件 + `contrib/connectrpc`
  服务骨架)、`beauty add contrib`(列出/引入 contrib 模块,拼错给出候选)。
- **examples/observability**:OTel Collector + Tempo + Prometheus + Grafana 的 docker compose 栈,
  预置「Beauty 服务总览」看板(HTTP/gRPC RED、熔断器状态、业务指标、Go runtime、exemplar → trace)
  与自带流量发生器的 demo 服务。
- **docs**:新增 `docs/README.md` 文档索引(主题 → 包 → 示例 → 中英文);补齐 18 篇中文文档的
  英文版(`*-en.md`)。
- **authz**：新增 `pkg/api/authz`——授权机制,补齐"只认证不授权"的空白(在 `middleware/auth`/`token`
  确认身份+角色之上,判"能否对某资源做某动作")。`Subject`(id/角色/属性,放 context)+ `Enforcer`
  接口(`Authorize(sub,action,resource)`→nil/ErrDenied)+ 内置 **RBAC**(`Grant` + 通配 `*` / `/*`
  前缀,零依赖)+ HTTP 中间件 / gRPC 一元拦截器(无主体→401/Unauthenticated、拒绝→403/PermissionDenied,
  action/resource 由 mapper 从请求推导)。复杂策略(ABAC/动态/关系授权)由实现同一 `Enforcer` 的 contrib
  提供(`contrib/casbin`、`contrib/openfga`),调用点不变。`-race` 单测覆盖 RBAC 通配/context/HTTP/gRPC。
  - **`contrib/casbin`**——用 casbin/v2 实现 `authz.Enforcer`(RBAC 域/继承、ABAC、策略文件/DB adapter)。
    默认按 Subject 每个角色 Enforce,`WithSubjectID`/`WithMapper` 可调映射。进程内 model+policy 单测,`-race` 通过。
  - **`contrib/openfga`**——用 OpenFGA(Zanzibar 式 ReBAC)实现 `authz.Enforcer`,经 Check API 判定细粒度
    关系权限;默认映射 user/relation/object,`WithMapper` 可调。httptest 打桩单测,`-race` 通过。
  - casbin/openfga 实现核心 `pkg/api/authz.Enforcer` 故 `require github.com/rushteam/beauty`(核心 v0.2.0 起含 authz)。
- **syncx**：新增 `pkg/foundation/syncx`——一组便捷的并发原语(泛型,仅依赖 stdlib + `golang.org/x/sync`),补齐
  常被手搓、易写错的模式:`Map`/`ForEach`(带并发上限 + 错误聚合,首错取消其余)、`SingleFlight`
  (相同 key 去重合并,防缓存击穿)、`Batcher`(按大小/时间 flush 批处理)、`Debounce`/`Throttle`
  (去抖/限频)、`Future`/`Async`(异步跑 + Await 取结果,panic 转错误)。全部 `-race` 单测通过。
- **buildinfo**：新增 `pkg/foundation/buildinfo`——运行时暴露构建信息(版本/commit/构建时间/Go 版本/模块/dirty),
  用于 `/version` 端点、启动日志、诊断。零依赖(仅标准库)。两来源自动合并:ldflags 注入的包级变量
  (`-X .../buildinfo.version=...`)优先,缺失项用 `runtime/debug.ReadBuildInfo` 的 VCS 元数据回退。
  `Get()`/`String()`(单行摘要)/`Handler()`(输出 JSON 的 `http.Handler`)。单测覆盖默认/ldflags 覆盖/Handler。
- **contrib**：新增 `contrib/` 多模块区,放**依赖较重**的可选集成——每个子目录是**独立 Go 模块**
  (`github.com/rushteam/beauty/contrib/<name>`,自带 go.mod,与已有的 `tools/` 同套路)。核心
  `github.com/rushteam/beauty` 只留轻量机制/接口,重依赖实现进 contrib:不 import 就零负担、可自己
  照接口实现、可独立钉版本;核心 `go build ./...` 不编译 contrib(模块边界隔离),依赖与 CI 不受影响。
  首个模块 **`contrib/gorm`**——GORM 集成(读写分离 dbresolver、otelgorm 链路、gorm→slog 日志桥含
  慢查询告警、连接池、`TranslateError`+`IsDuplicatedKey` 错误映射、`Write()`/`Read()` 切主从、
  `Ping`/`Close`)。`Open`(MySQL DSN)/`OpenWith`(任意 `gorm.Dialector`,支持 Postgres/SQLite/测试)。
  不 import 核心,仅依赖标准库 slog + OTel 全局 Provider,亦可脱离框架单用。sqlite 内存 + 合成错误
  单测覆盖 CRUD/读写句柄/唯一键判定,`-race` 通过。
  - **`contrib/nats`**——`pkg/messaging/mq` 的 NATS broker 绑定,实现 `Publisher`/`Subscriber`:topic→subject、
    `mq.WithGroup`→NATS queue group(竞争)/ 不设组扇出、Headers 与 Key 透传、订阅随 ctx 退订;
    at-most-once(要持久化用 JetStream)。内嵌 `nats-server` 做真实往返单测(扇出/队列组/退订),`-race` 通过。
  - **`contrib/kafka`**——`pkg/messaging/mq` 的 Kafka broker 绑定(segmentio/kafka-go),实现 `Publisher`/`Subscriber`:
    topic/Key/Headers 映射、consumer group=mq group、**at-least-once**(handler 成功后提交 offset);Kafka
    消费必须带 group(否则 `ErrGroupRequired`)。单测覆盖消息映射与 group 前置校验(broker 互操作需外部环境)。
  - **`contrib/elasticsearch`**——薄封装 go-elasticsearch/v8:`New`/`Ping`/`Search`(原始 JSON)/`Index`/`ES()`,
    独立不依赖核心。httptest 打桩单测(含 v8 product-check 头),`-race` 通过。
  - **`contrib/natsjs`**——`pkg/messaging/mq` 的 NATS **JetStream** 绑定,持久化 + **at-least-once**:`EnsureStream` 建流、
    Publish 落盘、`mq.WithGroup`→durable consumer(竞争、断线续)/ 不设组 ephemeral(扇出)、AckExplicit
    (成功 Ack / 失败 Nak 重投)。内嵌开启 JetStream 的 `nats-server` 做真实往返单测(先发后订的持久化、Nak 重投),`-race` 通过。
  - **`contrib/llm`**——面向 AI 应用的 provider 无关 LLM 客户端(**纯标准库、零外部依赖**,HTTP 直连
    provider REST,不引 SDK)。`Client`(Generate/Stream 流式 token)+ `Embedder` 接口;子包
    `llm/openai`(chat + embeddings,BaseURL 可对接兼容网关)、`llm/anthropic`(messages);中间件
    `Fallback`(跨 provider 切换)/`Retry`/`Metered`(用量+延迟回调,接 OTel/账单由你定,故不绑 OTel)。
    httptest 打桩单测覆盖 Generate/Stream/Embed/Fallback/Metered,`-race` 通过。多厂商:智谱/Kimi/
    MiniMax/通义千问(DashScope)/DeepSeek 等 **OpenAI 兼容**端点换 `WithBaseURL` 即用(提供
    `BaseURL*` 常量);**Azure OpenAI** 用 `NewAzure`(api-key 头 + deployment 路径 + api-version);
    AWS Bedrock 因 SigV4 + 按模型报文需独立适配(不在本模块)。
  - **`contrib/mcp`**——Model Context Protocol 集成,薄封装官方 `modelcontextprotocol/go-sdk`:把服务
    暴露成 AI 工具/资源/提示(`AddTool[In,Out]` 由 SDK 泛型**自动反射 JSON Schema**)、`HTTPHandler`
    (Streamable HTTP,挂 webserver)、`NewStdioService`(结构上满足 `beauty.Service`);客户端 `DialHTTP`/
    `DialCommand`/`Connect` + `ListTools`/`CallTool`。InMemory + httptest 端到端单测,`-race` 通过。不 import 核心。
  - **`contrib/vector`**——RAG / 语义检索的向量存储抽象(**纯标准库、零外部依赖**)。`Store` 接口
    (Upsert/Query topK/Delete)+ `MemoryStore`(暴力余弦,并发安全,dev/小规模直用)+ `Cosine` 助手;
    配 `contrib/llm` 的 Embedder 搭 RAG,大规模换 pgvector/qdrant 实现同接口。单测覆盖余弦与增查删/降序/混维。
  - **`contrib/sqldb`**——`database/sql` 读写分离 + OTel,配合 **sqlc**(生成的 `Queries` 吃 `DBTX`,本模块
    `Writer()`/`Reader()` 即 `DBTX`)/ sqlx / 手写 SQL。`Open`(主 + 多副本,otelsql 埋点、连接池)、`Writer()`
    (主)/`Reader()`(副本轮询,无副本回退主)/`Primary()`(开事务/迁移)/`Ping`/`Close`;`RW()` 自动路由
    (Exec→主、Query→从)+ `Primary(ctx)` 逃生口(应对 `INSERT...RETURNING`/`SELECT...FOR UPDATE` 的路由坑)。
    不 import 驱动与核心。双内存 sqlite 库单测验证路由落点,`-race` 通过。
  - 其中 nats/natsjs/kafka 实现核心 `pkg/messaging/mq` 接口故 `import` 核心(`replace => ../..` 本仓解析);gorm/sqldb/elasticsearch 独立。
- **mq**：新增 `pkg/messaging/mq`——传输无关的消息队列抽象,补齐框架跨服务异步的空白(此前只有进程内
  `eventbus` 扇出 + `webhook` HTTP 推)。`Publisher`/`Subscriber` 接口(订阅按 ctx 绑定生命周期,
  同时适配 NATS push 与 Kafka pull 语义)+ `Consumer`(把一组订阅包成 `beauty.Service`:
  Start/String/Ready,随 app 停机)+ 处理中间件(`Chain`/`Recover`/`Retry`)。**队列组**
  (`WithGroup`)竞争消费用于多副本水平扩展,不设组则扇出(对齐 NATS queue group / Kafka consumer
  group)。自带**零依赖进程内实现** `NewInProc`(channel + 轮询),用于单体/开发/测试;真 broker
  作为 opt-in 子包实现同一接口,不强引依赖。序列化/trace 透传/分区键/broker 选型是 policy;投递
  保证由 broker 决定(进程内为 at-most-once,用 Retry 兜瞬时错误;可靠"改库+发消息"的 Outbox
  依赖持久层暂未做)。示例 `examples/mq`。单测覆盖扇出/队列组负载均衡/订阅随 ctx 解除/Consumer
  生命周期/Retry/Recover/关闭,`-race` 通过,无新依赖。
- **shard**：新增 `pkg/store/shard`——有状态服务多副本分片路由的薄机制。用一致性哈希(复用
  `pkg/store/loadbalance.ConsistentHash`)把每个 key(streamKey/roomID/userID)确定性归属到某实例:
  `Sharder.Owner(key)`/`IsLocal(key)`,成员集可随服务发现动态 `SetMembers`。`Router` 是
  `http.Handler`,按 key 把非本地请求反向代理给归属实例(WebSocket 亦可,带防环标记头),本地 key
  交本地 handler——从而让 `media.Hub`、`webrtc/sfu` 房间、`gameloop` 房间、`presence` 这些进程内
  单实例服务水平扩多副本而无需改成分布式(分片层坐在前面)。成员来源(服务发现)、key 提取
  (`PathHeadKey` 与 Hub 的 `/{key}/…` 对齐)、权重都是 policy。单测覆盖归属稳定/唯一、空集为本地、
  反代到 owner、防环、成员变更迁移,`-race` 通过。
- **docs**：新增 `docs/media-validation.md`——媒体链路**真机验证清单**(RTMP→LL-HLS、多路 Hub、
  WHIP/WHEP、SFU 会议、分片)。单测只验证产出结构,本清单给出可照抄的 ffmpeg 命令 + 真实播放器
  (Safari/hls.js/ffplay)检查点 + 延迟/断流/泄漏红线,上线前照跑。
- **media/hlsmux**：新增 `pkg/media/hlsmux`——RTMP 采集(H.264+AAC)→ HLS 的主力路径,把 FLV 喂给
  `bluenviron/gohlslib`(新增 `gohlslib/v2` + `mediacommon/v2` 依赖),产出产线级
  HLS:MPEG-TS / fMP4 / **LL-HLS(低延迟)**。由 gohlslib 负责分片、播放列表(含 LL-HLS
  `EXT-X-PART`/`PRELOAD-HINT` 与阻塞式刷新)、fMP4 init 段等全部细节。`Bridge` 同时实现
  `rtmp.Handler`(收流)与 `http.Handler`(播放,拿到 SPS/PPS+首关键帧后惰性起 muxer,未就绪回
  503),幂等 `Finish()` 满足 `media.Stream` 可直接进 `pkg/media.Hub` 做多路管理,亦可作为
  `hls.Master` 的一路 ABR 变体(`http.Handler`)。与 `pkg/media/hls` 分工:RTMP→HLS 走本包;需要
  **通用分片入口**(喂 ffmpeg 现成分片)、**跨码率 ABR 主清单**、**可插拔对象存储 `Store`** 时用
  `pkg/media/hls`。存储:gohlslib 默认内存,`WithDirectory` 落盘给 CDN(LL-HLS variant 不支持落盘)。
  边界照旧——分片/LL-HLS 参数经 Option 透出,转码/鉴权/多码率在框架外。示例
  `examples/live-hls-gohlslib`(单路)、`examples/live-multi`(多路 + OTel 指标)。单测覆盖 FLV
  解析纯函数 + 用真实 SPS/PPS/ASC 喂帧由 gohlslib 自身校验产出、以及 Hub/ABR 集成,`-race` 通过。
- **media/webrtc/sfu**：在 `pkg/media/webrtc` 之上新增 `sfu` 子包——多人实时音视频的
  「会议室」SFU 原语(选择性转发,不混流不转码)。补齐 WHIP/WHEP 覆盖不到的 **N↔N 动态
  成员**那一档:每人推自己的轨道、订阅其他所有人,成员进出由服务端重协商。**无 glare 模型**:
  客户端只在加入时发一次 offer,此后所有重协商一律由服务端作为 offerer 发起(`resync` 在信令
  未落定时自动推迟、answer 到达后重试)。信令**传输无关**——`Room.Join(id, send)` 通过 `send`
  回调推信令、`Participant.HandleSignal` 吃客户端信令,承载(WebSocket 等)由上层决定。鉴权、
  房间划分、音/视频、混流(MCU)、主讲人检测、STUN/TURN、录制全留 policy。示例
  `examples/webrtc-voice-room`(pkg/transport/ws 信令 + 浏览器多人语音)。进程内多方单测覆盖真实 ICE +
  双向收流 + 重协商 + 离开回收,`-race` 通过。
- **media/webrtc**：新增 `pkg/media/webrtc`——WebRTC 的 WHIP(采集)/WHEP(分发)薄机制,
  基于纯 Go 的 pion/webrtc(零 cgo,新增 `pion/webrtc/v4` + `pion/rtp` 依赖)。面向**亚秒级、
  交互式**实时媒体(连麦/云游戏/实时协作),和 `pkg/media/hls`(多秒级、可过 CDN 分发)互补,
  与 `pkg/transport/quic`+`pkg/game/gameloop` 同属「实时」家族。WHIP/WHEP 本质同为「HTTP 一发一答 SDP 协商、
  服务端做 answerer」:`NewWHIP`/`NewWHEP` 是 `http.Handler`(挂 `beauty.WithWebServer` 即可,
  不自起监听),负责 SDP/ICE 协商 + 资源生命周期(`Location`/`DELETE`/断连自动回收);
  `Answer` 暴露协商原语,`Pipe` 做 RTP 纯包转发(不转码,SFU 最小原语),`NewLocalTrackFor`
  按远端编解码建可写轨道,`NewAPI` 装配默认编解码 + 拦截器。鉴权、转发拓扑(SFU/MCU)、
  STUN/TURN、编解码档位、CORS 全留 policy。示例 `examples/webrtc-whip-whep`(一推多播最小 SFU,
  浏览器/OBS 推流 → 多浏览器播放)。端到端单测覆盖真实 ICE 环回 + RTP 转发 + DELETE 拆除。
- **media/hls**：新增 `pkg/media/hls`——直播/点播 HLS origin(滚动分片窗口 + m3u8 播放列表
  生成 live/VOD + `http.Handler` 挂 webserver 分发)。纯 Go 零 cgo,**不做编解码/切片**,
  分片由上游(ffmpeg 或其它 muxer)`Append` 进来。支持 TS 与 fMP4(`EXT-X-MAP` init
  分片)。**分片存储可插拔**:`Store` 接口 + 内存/磁盘实现(`WithStore`),对象存储可自实现。
  **ABR 多码率**:`Master`/`Variant` 生成 `#EXT-X-STREAM-INF` 主清单并按变体名路由,变体
  Handler 可接 `*Stream` 或 `http.FileServer`(适配进程内或 ffmpeg 外部转码产物)。
  **LL-HLS 低延迟**:`WithPartTarget` 开启部分分片(`AppendPart`/`CompleteSegment`),播放列表
  带 `EXT-X-PART`/`PART-INF`/`SERVER-CONTROL`/`PRELOAD-HINT` 并支持阻塞式刷新
  (`_HLS_msn`/`_HLS_part`)。示例:`examples/hls`(合成分片)、`examples/live-transcode`
  (拓扑 A:RTMP→ffmpeg 多码率转码→ABR HLS)。
- **media/rtmp**：新增 `pkg/media/rtmp`——RTMP 采集服务端,薄封装 `yutopp/go-rtmp`
  (新增依赖)。接受 OBS/ffmpeg 推流,把每路流的 metadata/audio/video(FLV tag body)
  交给业务 `Handler`;`Server` 结构上满足 `beauty.Service` 可直接 `WithService` 挂进框架。
  **鉴权**:连接级 `WithConnectAuth`(按 app/tcUrl)+ 推流级 `PublishFunc` 返回 nil 拒绝。
  只负责收流,不转码。
- **media**：新增 `pkg/media`——直播/视频服务的编排薄机制。`Hub[S media.Stream]` 做**多路流管理**
  (streamKey→Session 注册表 + 生命周期 + 按 key 路由 + 防重复推流,`Session.Context`
  供外部后台任务随流停机);按流类型泛型化,`Stream = http.Handler + Finish()`,可承载
  `*hlsmux.Bridge`(gohlslib)或 `*hls.Stream`(自研 origin),故 `pkg/media` 不依赖 `pkg/media/hls`。
  `Supervisor` 做**子进程监督**(ffmpeg 等,启动/按 `pkg/resilience/backoff`
  退避重启/优雅停,命令构造留 policy);`Metrics` 基于 OTel 全局 Meter 上报运维指标
  (`media.streams.active` / `publish` / `rejected` / `ingest.bytes` / `segments` /
  `transcode.restarts`,未配 telemetry 时 no-op)。示例 `examples/live-multi`(多路 + 指标)。
- **quic**：新增 `pkg/transport/quic`——基于 quic-go 的连接层,作为 `pkg/transport/ws`(WebSocket/TCP)
  之外面向实时/游戏同步的可选传输(opt-in 子包,新增 `quic-go` 依赖)。一条连接同时
  提供**可靠有序流**(`OpenStream`/`AcceptStream`,多路复用、跨流无队头阻塞——关键指令)
  与**不可靠数据报**(`SendDatagram`/`ReceiveDatagram`,RFC 9221——高频状态/位置更新,
  丢了不重传不阻塞)。`Server` 结构上满足 `beauty.Service`,可直接 `WithService` 挂进
  框架;`Dial` 客户端;`DevTLSConfig` 提供开发用自签证书(生产用 `WithTLSConfig`)。
  性能相关:`ListenUDP` 建 socket 时尽力把收发缓冲提到 7MB,`WithPacketConn` /
  `WithTransport` / `WithDialTransport` 支持自备(缓冲调优的)UDP socket 与
  `quic.Transport` 复用(一条 socket 同承载监听 + 拨号),包注释附 sysctl 提示。
  端到端示例见 `examples/statesync-quic`(指令走可靠流、状态走不可靠数据报)。
- **gameloop**：新增 `pkg/game/gameloop`——「机制而非策略」的定步长游戏循环原语(定步长
  tick、并发输入聚合、经 `stream.Broadcaster` 扇出、结构上满足 `beauty.Service`
  可直接 `WithService` 挂进框架)。帧同步/状态同步的服务端骨架,同步策略全在
  `Handler.OnTick` 里、不进框架。仅依赖 `pkg/messaging/stream`。两个参考示例展示同一个
  `Room` 换 `OnTick` 即切换策略:`examples/gameloop`(帧同步/lockstep,下发输入,
  bot 自校验逐帧输入全端一致)、`examples/statesync`(状态同步,服务器权威模拟 +
  `pkg/game/spatial` AOI 视野过滤,下发状态)。
- **dlock**：新增 URL/DSN 工厂，与 `conf.New` 的 scheme 工厂模式对齐——
  `dlock.New(dsn)` 构造 `Locker`、`dlock.NewElector(dsn)` 构造 `Elector`，空导入对应
  infra 子包即注册（`etcd`/`etcdv3`、`consul`、`redis` 注册两者；`k8s` 只注册 Elector）。
  cron 的 `WithLeaderElector` 可直接吃 DSN 构造出的 elector。
- **kvstore**：`pkg/infra/etcd` 新增 `kvstore.Store` 的 etcd 实现（lease 做 TTL、
  可精确查剩余；事务/CAS 做 SetNX/Incr）。与 redis 实现互补——etcd 秒级 TTL、
  已有 etcd 免再引 Redis；redis 毫秒级 TTL、`Incr` 原生原子。
- **docs**：新增 `pkg/infra/README.md`——基建适配层总览（能力矩阵 + 各后端
  conf/dlock/kvstore/discover 的 DSN 与最小用法）。
- **dlock**：分布式锁/选主后端补齐两家——
  - **consul**（`pkg/infra/consul`，零新依赖）：基于 session + KV Acquire 实现
    `Locker`（含真非阻塞 `TryLock`）+ `Elector`，`RenewPeriodic` 续期,`NewDLock` /
    `NewDLockFromConfig` 构造;
  - **redis**（`pkg/infra/redis`，新增 `go-redis/v9` 依赖）：单节点 SET NX PX +
    Lua CAS 释放/续期实现 `Locker` + `Elector`(如实标注非 Redlock 的单节点语义)。
- **kvstore**：`pkg/infra/redis` 新增 `kvstore.Store` 的 Redis 实现,给
  counter/cooldown/idempotency 等原语一个真正跨实例共享的后端。
- **conf**：新增基于 k8s ConfigMap / Secret 的配置中心后端（opt-in 子包
  `pkg/infra/k8s`，空导入注册 `configmap` / `secret` scheme）。纯 k8s 部署无需额外
  运维 nacos/etcd 即可热更新配置——`conf.New("configmap://<ns>/<name>/<dataKey>")`，
  按 `metadata.name` watch 目标资源、断线指数退避重连、按值去重避免无谓重载。
- **logger**：`pkg/service/logger` 新增 `NewTraceHandler`，包装任意 `slog.Handler`，
  在使用 `slog.*Context` 记录日志时自动注入当前 span 的 `trace_id` / `span_id`。
- **grpcclient**：客户端 xDS 支持——`xds:///service` 目标，opt-in 子包
  `pkg/client/grpcclient/xds`（空导入注册 resolver，`WithCredentials()` 提供 xDS mTLS）。
- **tools**：脚手架新增 `clean` 整洁架构模板（domain/application/adapter/infra/bootstrap
  四环 + user 示例），`beauty add handler|job` 增量生成器，`dev --watch` 热重载，
  `--module` / `--dry-run` / `--with-docker` / `--with-k8s` / `--with-ci` 选项，
  生成项目内置版本注入（`VERSION` + `-ldflags -X`）与统一 Makefile。

### Changed
- **ci**：新增 GitHub Actions(`.github/workflows/ci.yml`):core 作业跑 gofmt/vet/build/`go test -race`
  + **校验核心不 import contrib** + govulncheck;contrib 作业按模块矩阵(9 个)各自 gofmt/vet/test/
  govulncheck;tools 作业 build/vet。配套对全仓做了一次 `gofmt` 统一。
- **infra/redis**：`NewClient` 支持 OTel 埋点——新增 `WithTracing()`/`WithMetrics()` 选项,基于
  `redisotel` 给每条 redis 命令产生 span 与命令级 metrics(用 beauty telemetry 配好的全局
  Tracer/Meter Provider,未配则 no-op);`Config` 补 `PoolSize`/`MinIdleConns`/`DialTimeout`/
  `ReadTimeout`/`WriteTimeout` 连接池与超时字段(零值用 go-redis 默认)。分布式锁/KV 共用的
  客户端从此可观测。新增依赖 `redisotel`(其依赖 go-redis/otel 核心已有),go-redis 升至 v9.21。
- **client**：把已有的韧性原语接进**直连/普通客户端**(此前只有服务发现版客户端接了节点级
  熔断+重试)。HTTP `resty.NewHTTPClient` 新增 `WithRetry`(基于 `pkg/resilience/backoff.Policy`:默认只重
  试幂等方法的瞬时失败——网络错误/429/502/503/504,遵守 `Retry-After`、请求体自动重放)、
  `WithRetryable`(自定义判定)、`WithCircuitBreaker`(复用 `middleware/circuitbreaker` 的
  RoundTripper);传输链为**熔断→重试→otel→base**(熔断最外:一次逻辑请求一个样本,打开即短路
  不进重试)。gRPC `grpcclient` 新增 `WithCircuitBreakerInterceptor`(接入请求级熔断拦截器,直连
  与发现模式均生效),与发现版的节点级 `WithCircuitBreaker` 互补;gRPC 重试默认已由 service config
  开启。单测覆盖重试/不重试幂等性/体重放/ctx 取消/熔断短路,`-race` 通过,无新依赖。
- **infra/discover**：收敛各后端的 client 构造——`pkg/infra/{etcd,consul,k8s}` 各暴露
  `NewClient` / `NewClientset`，`pkg/service/discover/{etcdv3,consul,k8s}` 改为复用
  （消除与配置中心/分布式锁重复的连接构造，对齐 nacos 早已复用 `infra/nacos` 的做法）。
- **dlock/k8s**：`pkg/infra/k8s` 新增 `NewElectorFromConfig`（从 kubeconfig/集群内配置
  直接建 clientset），对齐 `etcd.NewDLockFromConfig` 的便捷构造。
- **tools**：升级到 `tools` v0.1.0；生成的 `go.mod` 升级 `go 1.26` 与当前 beauty 版本；
  模板 logger 默认接入 `NewTraceHandler`，生成项目日志自动带 trace 关联。

### Security
- **toolchain**：go.mod 固定 `toolchain go1.26.5`，修掉 govulncheck 判定为**可达**的
  8 个 Go 标准库漏洞(crypto/tls、crypto/x509、net/http HTTP/2 无限循环、html/template
  XSS 等)。修复后 `govulncheck ./...` 可达漏洞归零(其余 dependabot 告警均为不可达的
  间接依赖噪音)。
- **contrib/toolchain**：为全部 contrib 模块(gorm/sqldb/elasticsearch/nats/natsjs/kafka/llm/
  vector/mcp)固定 `toolchain go1.26.5`,消除各自 govulncheck 判定为可达的标准库漏洞。全仓
  (核心 + 全 contrib)`govulncheck` 可达漏洞归零;GitHub 提示的 14 个依赖告警经核实均为**不可达**噪音。

### Fixed
- **tools**：修复模板与框架 API 漂移导致生成项目无法编译的问题（中间件接口、
  注册中心字段、cron 模板坏死包、unified 服务组合裁剪等）。详见
  [tools/README.md](tools/README.md) 的 v0.1.0 条目。

> 注：使用 `tools` 生成依赖上述 `logger.NewTraceHandler` 的项目时，
> 需待该框架变更发布后（脚手架会执行 `go get github.com/rushteam/beauty@latest`）方可拉取到。

## 近期亮点（按提交）

- `feat(config)`：`WithConfig` 配置热重载与示例。
- `feat(webhook)`：事件驱动的 webhook 通知器。
- `feat(featureflag)`：本地特性开关与 A/B 实验。
- `feat(vars)`：`${KEY}` / `${KEY:-default}` 配置插值。
- `feat(middleware/callbacks)`：将 callbacks 切面接入 http/grpc。
- `feat(sse,ws)`：基于 `stream.Broadcaster` 的广播辅助。
- `feat(options)`：分层函数式选项。
- `feat(stream)`：面向多订阅者的扇出广播器。
