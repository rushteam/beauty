# Beauty 控制接口、终端提示与多流调度

这三项能力可以分别启用。HTTP 控制面使用 JSON 与 SSE，终端提示只由 CLI 写入，二进制分流用于应用自行管理的有序连接。现有服务、Console 命令和 WebSocket 的行为保持不变。

## 本地体验

在仓库根目录执行。示例只监听回环地址，使用一次性随机凭据，启动后每秒更新一次活动快照。等服务打印监听日志后执行查询。

```sh
export BEAUTY_CTL_TOKEN="$(openssl rand -hex 32)"
(cd tools && go build -o ../beauty-ctl ./cmd/beauty)
go run ./examples/control &
./beauty-ctl ctl list
./beauty-ctl ctl describe app.status
./beauty-ctl ctl call app.status
./beauty-ctl ctl call activity.list
./beauty-ctl ctl events
./beauty-ctl ctl events --follow
```

退出订阅后用 `fg` 将示例切回前台，按 Ctrl+C 停止。凭据由环境变量读取，敏感 JSON 参数可通过 `ctl call NAME -` 从标准输入传入。默认地址为 `http://127.0.0.1:6070/control`。远端使用 `ctl --url https://管理域名/control list`，或使用 `ctl --socket /path/to/admin.sock list` 连接本地 HTTP Unix socket。HTTP 明文只允许回环 IP 或 Unix socket，客户端拒绝重定向。SSH 转发或 Tailscale 网络由部署层提供。

## 挂载与授权

参见[可运行示例](../examples/control/main.go)。在独立管理监听器上挂载 `http.StripPrefix("/control", registry.Handler())`。外层认证中间件用 `authz.ContextWithSubject` 注入可信身份，不要直接信任请求提供的角色和主体。服务端自行设置认证、限流和超时。使用 Cookie 认证时还须防范跨站请求。

| 接口 | 权限和语义 |
|---|---|
| GET /methods | 仅列出主体可以调用的方法 |
| GET /methods/{name} | 查看方法描述、读写属性与可选输入输出 Schema |
| POST /methods/{name} | 只读方法需要 `control.read`，其他方法默认需要 `control.write`，资源名为方法名 |
| GET /events | 需要对 `events` 的 `control.watch`，每条通知再次检查方法权限 |

- 注册方式为 `control.Register(registry, method, typedHandler)` 或 `registry.Register(method, rawHandler)`。参数须为不超过 1 MiB 的 JSON 对象。类型化版本拒绝未知字段。Schema 用于发现，必填字段、范围、对象归属与幂等性由处理函数验证。
- 缺少主体、授权器或审计出口会拒绝调用。未知方法和无权调用共用 403。要公开的输入和权限错误分别返回 `control.ErrInvalid` 和 `control.ErrDenied`。其他内部错误、panic 对外统一返回 500。审计包含主体、方法和状态码，省略输入输出。审计出口未配置时拒绝执行。已配置的出口在操作完成后写入失败或发生 panic 时记录告警，保留操作结果，不能保证审计与业务写入的原子性。
- `control.NewActivities(registry, "activity.list", 128)` 按 ID 保存当前进程的有界快照。用 `Report` 更新，用 `Clear` 移除。满时仍可更新已有记录。不同可见范围使用独立方法。摘要中不要写入密钥和原始模型输出。
- `registry.Changed(name)` 通过有界广播发送方法名。先建立订阅，再拉快照。慢读者可能漏掉通知，重连或定时重新读取快照。CLI 仅输出已收到空行分隔符的完整事件，断线时尚未收到事件或只收到半条事件会返回错误。需要可靠回放时使用持久化事件日志。

## Agent 和 MCP

[可执行的 Agent 测试示例](../contrib/llmservice/control_example_test.go)注册了三个控制方法。Runner 与 AgentService 共用同一个 checkpoint store。示例中的读者可以查询和等待，取消需要单独授权。每次调用还会检查 run 归属。接入后可执行以下命令。

```sh
beauty ctl call agent.inspect '{"run_id":"example"}'
beauty ctl call agent.wait '{"run_id":"example"}'
beauty ctl call agent.cancel '{"run_id":"example"}'
```

`Inspect` 返回最后一次记录的事件类型、时间和游标，无法证明 worker 仍在线。`Wait` 在暂停、完成或报错时返回，调用者应设置超时。退出等待不会中断运行。`Cancel` 依赖底层 Agent 的显式取消支持，接受请求后还需观察最终状态。

单独挂载 `mux.Handle("/attach", svc.Attach(allowRunEvents))` 即可用 GET /attach?run_id=...&after=... 接入 SSE。浏览器重连时 Last-Event-ID 优先。授权回调在接入时和每次写出前执行，必须校验具体 run 的事件读取权限。事件可能包含模型内容。权限变更需要回调读取当前权限，不能仅依赖连接建立时的角色快照。重复的游标、页大小或无效查询编码返回 400。断开只停止订阅。继续暂停任务仍用原来的 Continue。多节点需要共享日志或将请求路由到持有该日志的节点。

MCP 服务通过 `mcp.AddControlTool(server, mcp.Tool{Name:"app.status", Description:"服务启动状态"}, registry.Call)` 显式导出一个方法。MCP 工具目录中的描述对该服务的客户端可见，调用仍按请求上下文中的主体鉴权。不要把来自工具参数的身份当作可信主体。

## CLI 与终端

```sh
beauty build --status
beauty dev --watch --status
beauty dev --watch --status --resume
```

- [OSC 7501](https://www.superlogical.com/rex/docs/build/program-status) 只向交互式 stderr 报告构建、运行、等待变更、完成或失败。运行状态不代表业务端口就绪。
- [OSC 7577](https://www.superlogical.com/rex/docs/build/program-resume) 仅支持默认配置的热重载。需终端提供有效的 OSC7577_TOKEN，且恢复时 PATH 中有 beauty。提示包含当前目录与固定命令，正常退出时清除。不会保存原始启动参数、环境变量或进程内存。dev 和 build 的子进程不继承 OSC7577_TOKEN 和 BEAUTY_CTL_TOKEN。

## 二进制分流

[pkg/transport/mux](../pkg/transport/mux) 复用 framing。每帧使用大端 uint32 长度、uint32 流 ID 和最多 64 KiB 数据。长度包括 ID。0 为控制流。此格式由 Beauty 定义，与 Rex 私有协议无互通约定。

为每条连接建立 `q := mux.New(16, 8, 4)`，最多允许 16 个排队中的普通流，每流 8 帧，控制流单独保留 8 帧。有普通流等待时，最多连续发送 4 个控制帧。队列有效载荷上界为 (16 + 1) × 8 × 64 KiB。生产者调用 `q.TrySend`，收到 `mux.ErrFull` 后自行选择重试、降级或断开。普通流按帧轮转，同一流保持 FIFO。

```go
// 每条连接一个写协程。调用方处理连接关闭、写超时和读取错误。
for {
    frame, err := q.Next(ctx)
    if err != nil {
        return err
    }
    if err := mux.Write(conn, frame); err != nil {
        return err
    }
}
```

对端循环调用 `mux.Read(conn)`，按 Stream 分发。`Reset(id)` 只清理本地排队数据，`Close()` 允许消费者排空至 EOF。读写双方需自行约定流 ID 和权限。套接字中已经发出的数据无法抢占。已有 QUIC 原生多流时优先沿用原生机制。

运行 `go test ./pkg/transport/mux -bench Backlog -benchmem` 比较相同队列中 64 个 16 KiB 数据帧之后加入小消息的情况。指标 bytes-before-control 只统计该小消息之前出队的字节数，不代表端到端延迟。
