# contrib/mcpagent —— MCP 工具 → agent.Tool 桥接(独立模块)

把 [`contrib/mcp`](../mcp) 客户端会话上的**远程 MCP 工具**桥接成 [`contrib/llm/agent`](../llm/agent)
的 `Tool`,于是 MCP server 暴露的工具能直接喂给 `agent.Runner` 驱动的 LLM 工具循环:

```
模型请求调用工具 → 桥接转发到 MCP server → 文本结果回传给模型 → 继续
```

这是刻意独立的**胶水模块**:它同时依赖 `mcp` 与 `llm/agent`,好让那两个模块彼此**零耦合**
(`llm` 不 import `mcp`、`mcp` 不 import `llm`,各自可单独用)。

## 用法

```go
import (
    "github.com/rushteam/beauty/contrib/mcp"
    "github.com/rushteam/beauty/contrib/llm"
    "github.com/rushteam/beauty/contrib/llm/agent"
    "github.com/rushteam/beauty/contrib/llm/openai"
    "github.com/rushteam/beauty/contrib/mcpagent"
)

// 1) 连到一个 MCP server(远程 HTTP / 本地子进程 / 进程内均可)
sess, _ := mcp.DialHTTP(ctx, "app", "https://tools.example.com/mcp")
defer sess.Close()

// 2) 把它的工具桥接成 agent.Tool(名字/描述/入参 schema 自动透传)
tools, _ := mcpagent.Tools(ctx, sess)

// 3) 交给 Runner,和 LLM 一起跑工具循环
r := &agent.Runner{Client: openai.New(key), Tools: tools}
resp, _ := r.Run(ctx, llm.Request{
    Model:    "gpt-4o",
    Messages: []llm.Message{{Role: llm.User, Content: "帮我算 2+3"}},
})
fmt.Println(resp.Content)
```

- **`Tools(ctx, sess)`**:列举会话上全部工具并各自桥接;通常建会话后调一次。
- **`ToolFrom(sess, t)`**:桥接单个工具(需要挑选/改名/包装时用)。
- 入参 schema 取自 MCP 工具的 `InputSchema`;调用转发到 `sess.CallTool`,内容块逐个转成文本、换行连接。
  MCP 报错(`IsError`/传输错误)转成 Go error —— 交给 `Runner` 会作为错误文本喂回,让模型自愈。

### 非文本结果

agent 的工具结果是文本,非文本内容块默认转成描述而不是丢弃:图片/音频为 `[image: image/png, 2048 bytes]`,
资源链接为 `[resource: 名称 <uri>] 描述`,内嵌文本资源直接给出内容;没有文本块时用 `StructuredContent` 的 JSON。

```go
tools, _ := mcpagent.Tools(ctx, sess,
    // 图片存对象存储,给模型一个可引用的地址(返回空串用默认描述)
    mcpagent.WithContentHandler(func(ctx context.Context, tool string, c mcp.Content) (string, error) {
        if img, ok := c.(*sdk.ImageContent); ok {
            return blobs.Put(ctx, img.Data, img.MIMEType)
        }
        return "", nil
    }),
    // 原始结果(含图片)直接推给前端展示
    mcpagent.WithOnResult(func(ctx context.Context, tool string, res *mcp.CallToolResult) { ui.Push(ctx, res) }),
)
```

`NewCatalog(opts...)` 与 `ToolFrom(sess, t, opts...)` 接受同样的选项。

## 把 agent 暴露成 MCP 工具(`ServeAgent`)

反方向:任意 `agent.Agent`(Runner、Chain、Team、`workflow.Engine.AsAgent`…)注册为 MCP server 上的工具,
供 Claude、IDE 或其它 agent 调用。入参 `{"input": "..."}`,结果为最终回复;每次调用是独立运行。

```go
srv := mcp.NewServer("assistants", "1.0.0")
mcpagent.ServeAgent(srv, runner,
    mcpagent.WithRequest(func(ctx context.Context, in string) llm.Request {
        return llm.Request{Model: "gpt-4o", Messages: []llm.Message{{Role: llm.User, Content: in}}}
    }),
    mcpagent.WithAutoResolve(policy, 0)) // 可选:暂停(工具审批)时自动决议
mux.Handle("/mcp", mcp.HTTPHandler(srv))
```

工具名/描述默认取 `agent.Info()`(`WithToolName`/`WithToolDescription` 覆盖)。客户端带 progress token 时,
agent 每完成一次工具调用发一条进度通知。agent 出错,或暂停且没有 `WithAutoResolve`(或决议为空)时返回 `IsError` 结果,
说明卡在哪个工具调用上。

## 按需发现(`Catalog`)

接了多个 MCP server、工具很多时,把每个工具都塞进请求会撑大上下文,而且 server 增减工具会改变工具定义、
让 provider 的前缀缓存失效。`Catalog` 只给模型三个固定的元工具:

| 工具 | 作用 |
|---|---|
| `mcp_search` | 按关键词搜工具名和描述(名称命中优先),可限定 server;空查询列出全部 |
| `mcp_describe` | 返回某个工具的完整描述与入参 JSON Schema |
| `mcp_call` | 调用工具,`arguments` 按 schema 传 |

```go
cat := mcpagent.NewCatalog()
cat.Add("github", ghSess)
cat.Add("jira", jiraSess)
r := &agent.Runner{Client: cli, Tools: cat.Tools()}
```

各 server 的工具列表首次使用时拉取并缓存;收到 MCP 的 `tools/list_changed` 通知时调
`cat.Invalidate("github")`(空串清全部)。某个 server 拉取失败只会出现在搜索结果的 `errors` 里,
不影响其它 server。`mcp_call` 能调目录里任意工具,需要审批时设置返回工具的 `Permission`,
或用 `agent.ToolPolicy` 按参数匹配。工具少时直接用 `Tools` 更省一轮调用。

## 边界

选连哪个 server、鉴权、给模型哪些工具、要不要人工审批都是 policy。本包只做
"列举 + 名称/入参透传 + 调用转发 + 结果转文本"与"agent → MCP 工具"的接线,不掺业务,也不内置任何工具。

> **版本**:本模块同时用到 `llm`(含 `llm/agent` 与工具调用)与 `mcp`,`go.mod` 里用
> `replace` 指向本地两模块联调;发布前去掉 `replace` 并把 `require` 指向已发布 tag。
