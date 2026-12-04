# contrib —— 可选集成(各自独立 Go 模块)

`contrib/` 下每个子目录是一个**独立的 Go 模块**(有自己的 `go.mod`,模块路径
`github.com/rushteam/beauty/contrib/<name>`),用来放**依赖较重**的第三方集成
(GORM、Elasticsearch、Kafka 等)。

## 为什么独立成模块

beauty 核心(`github.com/rushteam/beauty`)只保留轻量、通用的机制与接口。重依赖的具体实现
放进 contrib 独立模块,于是:

- **不用就零负担**:不 import 就不进你的依赖图——核心 `go.mod` 不会因为 gorm/ES 而变重。
- **可自己实现**:contrib 尽量面向核心的接口/约定编写(如 `pkg/messaging/mq` 的 `Publisher`、slog、
  OTel 全局 Provider),你完全可以照着自写一份、不用官方 contrib。
- **可钉不同版本**:各 contrib 独立打 tag、独立 `go get`,你能按需锁定版本,和核心解耦升级。

这与仓库里已有的 `tools/`(独立模块 `github.com/rushteam/beauty/tools`)是同一套路。

## 用法

```bash
go get github.com/rushteam/beauty/contrib/gorm@latest
```

各 contrib 在**自己的目录**里构建/测试(独立模块):

```bash
cd contrib/gorm && go test ./...
```

核心仓库的 `go build ./...` / `go test ./...` **不会**编译 contrib(模块边界隔离),
所以核心的依赖与 CI 不受 contrib 影响。

## 当前模块

| 模块 | 能力 | 主要依赖 |
|---|---|---|
| [`contrib/a2a`](a2a) | A2A (Agent-to-Agent) 协议胶水:beauty agent ↔ a2a-go;服务端 `RegisterRoutes` 暴露 StreamAgent,客户端 `NewAgent` 包装远程 agent | a2aproject/a2a-go、llm |
| [`contrib/agui`](agui) | AG-UI SSE 流式协议:POST → SSE 事件流;服务端 `Handler` + 客户端远程 agent | llm |
| [`contrib/connectrpc`](connectrpc) | Connect 协议一等公民集成:基于 `net/http` 的 Protobuf RPC,同时兼容 gRPC/gRPC-Web/Connect 三协议;服务端(`Server`)实现 `beauty.Service` + `discover.Service`,自动 H2C、gRPC 健康检查、OTel、按 protobuf 服务名注册到注册中心;客户端(`Transport`)实现 `http.RoundTripper`,集成服务发现 + 轮询负载均衡 | connectrpc.com/connect、grpchealth |
| [`contrib/kitex`](kitex) | Kitex Thrift 一等公民集成:嵌入 `cloudwego/kitex` Server 为 `beauty.Service` + `discover.Service`,按 Thrift 服务名注册到注册中心;客户端 `ResolverAdapter` 将 beauty Discovery 适配为 Kitex Resolver | cloudwego/kitex |
| [`contrib/codec/kitex`](codec/kitex) | Kitex 注册中心格式编解码:KVCodec (etcd) + Codec (nacos/consul),使 beauty 服务以 Kitex 原生格式注册,Kitex 客户端可直接发现 | 无(纯 beauty core) |
| [`contrib/codec/gozero`](codec/gozero) | go-zero 注册中心格式编解码:KV key `{name}/{id}`, value `host:port` 纯文本 | 无(纯 beauty core) |
| [`contrib/codec/kratos`](codec/kratos) | Kratos 注册中心格式编解码:KV key `/microservices/{name}/{id}`, value JSON endpoints | 无(纯 beauty core) |
| [`contrib/bun`](bun) | **推荐默认 ORM**(未指定时优先):读写句柄、连接池、**DB 弹性**;注意 Update 零值需 `Set`/`Column` | uptrace/bun、sqldb |
| [`contrib/gorm`](gorm) | GORM 集成:读写分离(dbresolver)、otelgorm 链路、slog 日志桥、错误映射、**DB 弹性**、**分布式 ID 号段 `SegmentStore`**(结构上满足 `pkg/idgen.SegmentStore`,一条原子 `UPDATE max_id+=step` 领段) | gorm.io/gorm、driver/mysql、otelgorm、sqldb |
| [`contrib/sqldb`](sqldb) | database/sql 读写分离 + OTel(otelsql) + **DB 弹性**,配合 **sqlc**/sqlx/手写 SQL | XSAM/otelsql |
| [`contrib/nats`](nats) | `pkg/messaging/mq` 的 NATS broker 绑定(queue group 竞争 / 扇出;at-most-once) | nats.go |
| [`contrib/natsjs`](natsjs) | `pkg/messaging/mq` 的 NATS **JetStream** 绑定(持久化、at-least-once、重投、断线续) | nats.go/jetstream |
| [`contrib/kafka`](kafka) | `pkg/messaging/mq` 的 Kafka broker 绑定(franz-go + kotel OTel;consumer group;at-least-once) | twmb/franz-go、plugin/kotel |
| [`contrib/rabbitmq`](rabbitmq) | `pkg/messaging/mq` 的 RabbitMQ (AMQP 0-9-1) 绑定(topic exchange;confirm 模式;at-least-once;竞争消费/扇出) | rabbitmq/amqp091-go |
| [`contrib/redisstream`](redisstream) | `pkg/messaging/mq` 的 Redis Streams 绑定(XREADGROUP 竞争消费;XREAD 扇出;at-least-once;无额外 broker) | redis/go-redis/v9 |
| [`contrib/mqtt`](mqtt) | `pkg/messaging/mq` 的 MQTT broker 绑定(IoT 设备接入):topic 通配符 `+`/`#`;`WithGroup` → MQTT v5 Shared Subscription 竞争消费;Headers → v5 UserProperties;QoS 0/1/2 决定投递保证;作为 beauty.Service 自动保活重连 | eclipse/paho.mqtt.golang |
| [`contrib/modbus`](modbus) | Modbus Master 采集器:按 `DeviceConfig` 周期轮询 Slave 寄存器(Coil/Discrete/Holding/Input)交给 Handler;`Writer` 写寄存器;`MQBridge` 把采集数据桥接到任意 `mq.Publisher`;支持 Modbus TCP / RTU over TCP | grid-x/modbus |
| [`contrib/opcua`](opcua) | OPC-UA 客户端(PLC/SCADA 数据采集与控制):`Client` 直接读写节点;`Subscriber` 基于 MonitoredItems 值变化通知并实现 `mq.Subscriber`(topic = NodeID);`Poller` 周期轮询一组节点;三者均为 beauty.Service | gopcua/opcua |
| [`contrib/redisqueue`](redisqueue) | Redis 分布式任务队列(BullMQ 风格):优先级 + 延迟 + 重试 + 可见性超时 stalled 检测 + 生命周期事件;at-least-once,多 worker 水平扩展 | redis/go-redis/v9 |
| [`contrib/ginadapt`](ginadapt) | Gin ↔ beauty HTTP 中间件适配:标准 `func(http.Handler) http.Handler` 转 `gin.HandlerFunc` | gin-gonic/gin |
| [`contrib/graphql`](graphql) | GraphQL/BFF 层:gqlgen schema-first 封装为 beauty.Service + DataLoader + 复杂度限制 + APQ + 认证透传 + Federation + Subscription(WS/SSE) | 99designs/gqlgen |
| [`contrib/elasticsearch`](elasticsearch) | Elasticsearch 集成:健康 / 搜索 / 写入,暴露原始 JSON | go-elasticsearch/v8 |
| [`contrib/llm`](llm) | provider 无关 LLM 客户端:对话/流式/embedding/**工具调用** + Fallback/Retry/Metered/**Guard 护栏** + 多厂商(OpenAI 兼容 / Anthropic / **AWS Bedrock**)+ 薄 **agent 循环**(`llm/agent`,含审批/流式事件/Steer/Hooks + 统一 Agent 接口/**Planner**/**Team 移交**/**Parallel 并发**/**BestOfN**/**VerifyLoop** 编排 + 工具参数 **JSON 容错**/运行内**上下文压缩**(含**停滞守卫**)/**输出 Schema 校验**/**工具参数校验**/**层级预算 BudgetPool**/消息合并)+ **会话记忆** + **Agent Skills** | 无(纯 stdlib) |
| [`contrib/llmsession`](llmsession) | `llm/agent/session.Store` 的 SQLite / Redis 实现 | modernc.org/sqlite、go-redis |
| [`contrib/llmcheckpoint`](llmcheckpoint) | `llm/agent` RunStore / CheckpointStore 的 SQLite / Redis 持久化 | llm + modernc.org/sqlite、go-redis |
| [`contrib/llmservice`](llmservice) | 胶水:把 llm/agent 包装为 beauty.Service;worker 池 + SSE HTTP + MQ 消费 + 分布式锁/亲和路由 | llm + beauty core |
| [`contrib/agones`](agones) | Agones GameServer 生命周期 × `pkg/game/gameroom`(Ready/Drain/Shutdown + WatchContext);`Roster` 按名字登记多 Fleet,分配时带上 namespace | agones.dev/agones |
| [`contrib/vector`](vector) | 向量存储 / RAG 语义检索:Store 接口 + 内存实现,配 llm 搭 RAG | 无(纯 stdlib) |
| [`contrib/memoryvector`](memoryvector) | 胶水:Embedder + vector → `llm/agent/memory.Store`(语义长期记忆) | llm + vector |
| [`contrib/mcp`](mcp) | Model Context Protocol:把服务暴露成 AI 工具(server)+ 消费(client),struct→schema 自动反射;OAuth 受保护资源一次挂载、令牌内省、无状态部署、浏览器引导、请求日志、`mcptest` | modelcontextprotocol/go-sdk |
| [`contrib/mcpskills`](mcpskills) | 把 `go:embed` 的 Skill 目录发布为 MCP Skills 扩展(SEP-2640)目录,并同时注册为普通 Resources | go-sdk(预发布版) + yaml |
| [`contrib/mcpagent`](mcpagent) | 胶水:把 `mcp` 的远程工具桥接成 `llm/agent.Tool`,喂给 agent.Runner 的工具循环 | llm + mcp + go-sdk |
| [`contrib/mcpauth`](mcpauth) | 胶水:用核心 `pkg/middleware/auth` 的 Authenticator/Authorizer 保护 MCP 端点,工具里 `auth.GetUserFromContext` 取用户 | 核心 + mcp + go-sdk |
| [`contrib/wasm`](wasm) | WebAssembly 插件运行时(wazero):沙箱化 wasm 模块 + host functions + "HTTP 中间件即 wasm" | tetratelabs/wazero |
| [`contrib/proxywasm`](proxywasm) | Proxy-Wasm ABI v0.2.1 兼容:Higress/Envoy 生态 WASM 插件无需修改即可作为 Beauty HTTP 中间件运行;HTTP Filter 子集(header/body/log/properties/send_local_response) | tetratelabs/wazero |
| [`contrib/s3blob`](s3blob) | `pkg/store/blob.Bucket` 的 S3 实现(AWS S3 / MinIO / R2 / OSS / COS 等 S3 协议存储):桶内前缀隔离、Range 下载、预签名直链 | minio/minio-go/v7 |
| [`contrib/jsvm`](jsvm) | JavaScript 扩展层(PocketBase JSVM 风格,goja 纯 Go):脚本里 `routerAdd`/`routerUse`/`cronAdd`/`hookAdd`/`eventSubscribe` 注册扩展,`$app`/`$http`/`$security`/`$filesystem`/`$os` 访问核心能力;实例池并发、超时中断、panic 自动重建实例;`WithGlobal` 暴露自定义 Go 能力 | dop251/goja |
| [`contrib/rlm`](rlm) | Recursive Language Model 风格的代码执行 agent:长文本作为 REPL 变量 `context`,goja 沙箱内用 `print` / `llm_query` / `FINAL` 逐段推理;子调用次数、单块执行时长、输出长度均有上限;`Agent.Tool` 可挂到上层 agent | dop251/goja、llm |
| [`contrib/mdrt`](mdrt) | Markdown 即代码:监听受限方言的 spec,下降成 jsvm 脚本并热切换;行为段由 LLM 生成函数体,例子不过不换代 | jsvm + llm |
| [`contrib/wasmagent`](wasmagent) | 胶水:把 `wasm` 的沙箱执行能力接到 `llm/agent`(技能脚本 wasm 执行 + wasm 模块即 agent.Tool) | wasm + llm |
| [`contrib/wasmopa`](wasmopa) | OPA 策略即 wasm:Rego 编译的 wasm 实现 `pkg/api/authz.Enforcer`,纯 Go 策略求值 | tetratelabs/wazero |
| [`contrib/casbin`](casbin) | `pkg/api/authz` 的 Casbin 授权引擎(RBAC 域/继承、ABAC、策略文件/DB) | casbin/v2 |
| [`contrib/openfga`](openfga) | `pkg/api/authz` 的 OpenFGA 关系授权(ReBAC,细粒度) | openfga/go-sdk |
| [`contrib/otelllm`](otelllm) | LLM AI 可观测性:OTel Trace/Metrics 装饰器(GenAI 语义约定)+ Agent run-tree Hooks + 增强版 Metered(含错误上报),可导出到 Jaeger/Tempo/Langfuse/LangSmith | otel/otel-sdk |
| [`contrib/p2p-webrtc`](p2p-webrtc) | `pkg/transport/p2p` 的 WebRTC DataChannel 传输:NAT 穿透(STUN/TURN) + 浏览器兼容;需信令服务配合 | pion/webrtc |
| [`contrib/spire`](spire) | SPIFFE/SPIRE Workload API:X509-SVID mTLS + SPIFFE ID→auth/authz | go-spiffe/v2 |
| [`contrib/console`](console) | Web 远程控制台:WebSocket 交互式命令行;命令注册 + Tab 补全 + Topic 推送 + 内嵌前端;适合线上运维/调试 | beauty core(ws) |
| [`contrib/webpush`](webpush) | Web Push（VAPID）：密钥生成、订阅 Store、SubscribeHandler、Send/SendToUser；配合 PWA Service Worker | SherClockHolmes/webpush-go |

`contrib/connectrpc` 和 `contrib/kitex` 实现核心 `beauty.Service` 和 `discover.Service` 接口,
分别将 Connect 协议和 Kitex Thrift 协议作为与 `grpcserver` 对等的一等公民服务类型(依赖核心)。
`contrib/codec/kitex` 与 `contrib/codec/gozero`、`contrib/codec/kratos` 同级,提供 Kitex 注册
格式编解码,实现跨框架服务互通。
`contrib/nats`、`contrib/natsjs`、`contrib/kafka`、`contrib/rabbitmq`、`contrib/redisstream`、`contrib/mqtt` 实现核心 `pkg/messaging/mq` 的 `Publisher`/`Subscriber`
接口,`contrib/casbin`、`contrib/openfga` 实现核心 `pkg/api/authz.Enforcer` 接口——这些都 `require
github.com/rushteam/beauty`(已对齐发布版本,无 `replace`);`contrib/spire` 对接核心 auth/authz 与
TLS 钩子(本地联调暂用 `replace`,发布前去掉);`contrib/gorm`、`contrib/sqldb`、
`contrib/elasticsearch`、`contrib/llm`、`contrib/vector`、`contrib/mcp` 不依赖核心,可完全独立使用
(其中 `llm`/`vector` 纯标准库、零外部依赖;`mcp` 的 `Service` 结构上满足 `beauty.Service`)。
`contrib/mcpagent` 不依赖核心,但依赖 `llm` 与 `mcp`(胶水模块,`go.mod` 用 `replace` 本地联调)。
`contrib/mcpauth` 依赖核心与 `mcp`(胶水模块),让 `mcp` 本身保持不依赖核心。
`contrib/mcpskills` 只依赖 go-sdk:Skills 扩展目前只在 go-sdk 预发布版本中提供,单独成模块让 `mcp` 继续停留在正式版 SDK 上。
`contrib/wasm` 不依赖核心,仅依赖 wazero(纯 Go),可独立使用。

## 版本

各模块独立打 tag(`<模块目录>/vX.Y.Z`),独立 `go get`:

```bash
go get github.com/rushteam/beauty/contrib/gorm@v0.8.6
go get github.com/rushteam/beauty/contrib/sqldb@v0.8.6
go get github.com/rushteam/beauty/contrib/nats@v0.8.6    # 依赖核心 beauty v0.8.6
```

依赖核心的 mq 模块默认按 `require` 的核心版本解析。若本地要同时改核心与该 contrib,临时在其
`go.mod` 加一行 `replace github.com/rushteam/beauty => ../..` 即可(提交/发布前去掉)。
> 注:不建议用覆盖全仓的根 `go.work`——各 contrib 与核心的间接依赖版本可能不一致(如
> `genproto` 新旧拆分),合并工作区会触发 ambiguous import。按需只对"核心 + 单个 contrib"
> 做局部 replace 更稳。

## 约定

- contrib 模块**不得**被核心模块 import(否则依赖就漏进核心了)。
- 优先通过核心的**接口**(如 `mq.Publisher`/`mq.Subscriber`)或**标准约定**(`log/slog`、
  OTel 全局 Provider)与框架协作,尽量少直接依赖核心包;能脱离框架单用更好。
- 边界仍是"机制而非策略":contrib 负责把第三方库按 beauty 的可观测/配置约定接好,
  建模、迁移、业务逻辑留给使用方。
