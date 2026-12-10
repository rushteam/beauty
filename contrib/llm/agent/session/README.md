# llm/agent/session —— 会话记忆(持久化 + 滚动摘要)

给 [`llm/agent`](..) 的 `Runner` 加"记得上一轮":把多轮对话历史持久化,超长时滚动摘要。
`Manager` 是 `Runner` 之上的薄编排,纯标准库、零外部依赖。每次跑完会记下一条 run
(子 run 挂在顶层下面)并把 token 用量累加到会话上,不从被摘要截断的消息回推。

```go
page, _ := sess.RunsPage(session.RunQuery{Limit: 20})          // 最新一页
older, _ := sess.RunsPage(session.RunQuery{Limit: 20, Before: &page.Oldest})
```

## 用法

```go
import (
    "github.com/rushteam/beauty/contrib/llm"
    "github.com/rushteam/beauty/contrib/llm/agent"
    "github.com/rushteam/beauty/contrib/llm/agent/session"
    "github.com/rushteam/beauty/contrib/llm/openai"
)

cli := openai.New(key)
r := &agent.Runner{Client: cli /*, Tools: ... */}

mgr := &session.Manager{
    Store: session.NewMemoryStore(), // 开发/测试/单副本；生产改用 contrib/llmsession
    Summarizer: &session.Summarizer{ // 可选:超阈值滚动摘要
        Client: cli, Model: "gpt-4o-mini", MaxMessages: 20, KeepRecent: 6,
        MaxInputTokens: 3000, // 可选:摘要请求只带放得下的完整前缀
    },
}

// 每轮只传本轮新输入;Manager 负责拼历史/摘要、跑 Runner、回写、保存。
out := mgr.Run(ctx, "session-123", r, llm.Request{
    Model:    "gpt-4o",
    Messages: []llm.Message{{Role: llm.User, Content: "接着上次说"}},
})
resp, err := out.Final()

// 或事件流(Final 时自动落盘)
for ev, err := range mgr.RunIter(ctx, "session-123", r, req) {
    // token / step / tool_* / final / error
}
```

- **`Store`**:`Load(id)`(不存在返回 `nil,nil`)/`Save`。内置并发安全的 `MemoryStore`,以及
  `FileStore`(每会话一个 JSON 文件,零依赖持久化);生产 SQLite/Redis 见
  [`contrib/llmsession`](../../../llmsession)。
- **`Manager.Run` / `RunIter`**：`req.Messages` 只放本轮新输入。`RunIter` 转发
  Agent 事件，并在暂停和完成时持久化。
- **`Summarizer`**:消息数超过 `MaxMessages` 时,把最早的一批折叠进 `Summary`,只留最近
  `KeepRecent` 条(用它自己的 `Client`/`Model` 生成摘要)。为 nil 则历史一直增长。

## 按完整轮次分叉

通过 `RunOutcome.RunID` 或 `Session.RunsPage` 选取已完成的顶层轮次。
`Manager.ForkAtTurn` 创建目标会话并复制日志到该轮结束为止。

```go
branch, err := mgr.ForkAtTurn(ctx, "session-123", "session-branch", runID)
if err != nil {
    return err
}
out := mgr.Run(ctx, branch.ID, r, nextRequest)
```

分支保留选中轮次及之前的消息、完整的工具调用和结果，以及对应的运行记录。
分支的审批、待续跑 ID 和其他会话元数据从空状态开始。工作区文件由调用方管理。
分叉需要同时支持 `Store` 和 `EventStore`。旧日志可用已完成的 run 记录和最终 assistant 消息定位。
如果分支日志已写入但保存快照失败，可用相同的来源、目标 ID 和 run ID 重试。

## 边界

存哪、何时摘要、保留多少条、摘要用哪个模型都是 policy(可配)。本包只做接口 + MemoryStore + FileStore + 编排。
会话历史包含 user/assistant 消息和工具往返。

## 生产建议

`MemoryStore` 在重启后丢失，不能跨副本共享；`FileStore` 适合单进程附属卷，不提供跨进程事务或写入协调。
多副本使用 `contrib/llmsession` 的 Redis 或 SQL Store，并以业务 session ID 路由。会话写入是 Store 的一致性边界：
若同一 session 可并发请求，Store 实现应使用版本/CAS 或业务侧串行化，避免最后一次写入覆盖另一轮。
