# llm-httpui — Agent SSE + checkpoint 回放

暴露 `contrib/llm/agent/httpui.Handler`:

按 run 查询历史用 `GET /events/page?run_id=run-demo&after=0&limit=100`。
订阅并重连用 `GET /events?run_id=run-demo&follow=true`，重连时带上上次收到的
`Last-Event-ID`。历史 JSON 的 `cursor` 与 SSE 的 `id` 使用相同的序号。

- `POST /run` — RunStream SSE
- `POST /continue` — ContinueStream SSE
- `GET /events?run_id=` — checkpoint 事件回放

```bash
go run ./examples/llm-httpui
```

默认 `127.0.0.1:8299`,启动时自带 stub agent 自测。
