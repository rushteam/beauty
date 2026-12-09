package mcpagent_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/mcp"
	"github.com/rushteam/beauty/contrib/mcpagent"
)

func connectServer(t *testing.T, ctx context.Context, srv *mcp.Server, opts *sdk.ClientOptions) *mcp.ClientSession {
	t.Helper()
	clientT, serverT := sdk.NewInMemoryTransports()
	go func() { _ = srv.Run(ctx, serverT) }()
	sess, err := sdk.NewClient(&sdk.Implementation{Name: "client", Version: "1"}, opts).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess
}

func rawTool(srv *mcp.Server, name string, res *mcp.CallToolResult) {
	srv.AddTool(&mcp.Tool{Name: name, InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) { return res, nil })
}

func mediaServer() *mcp.Server {
	srv := mcp.NewServer("media", "1")
	rawTool(srv, "chart", &mcp.CallToolResult{Content: []mcp.Content{
		&mcp.TextContent{Text: "销量趋势"},
		&sdk.ImageContent{Data: []byte("png-bytes"), MIMEType: "image/png"},
		&sdk.ResourceLink{URI: "file:///report.pdf", Name: "report.pdf", Description: "完整报告"},
		&sdk.EmbeddedResource{Resource: &sdk.ResourceContents{URI: "mem://note", Text: "备注内容"}},
	}})
	rawTool(srv, "stats", &mcp.CallToolResult{StructuredContent: map[string]int{"total": 42}})
	rawTool(srv, "broken", &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&sdk.ImageContent{Data: []byte("x"), MIMEType: "image/png"}}})
	return srv
}

func toolNamed(t *testing.T, tools []agent.Tool, name string) agent.Tool {
	t.Helper()
	for _, tl := range tools {
		if tl.Def.Name == name {
			return tl
		}
	}
	t.Fatalf("no tool %q", name)
	return agent.Tool{}
}

func TestResultKeepsNonTextContent(t *testing.T) {
	ctx := context.Background()
	sess := connectServer(t, ctx, mediaServer(), nil)
	tools, err := mcpagent.Tools(ctx, sess)
	if err != nil {
		t.Fatal(err)
	}
	out, err := toolNamed(t, tools, "chart").Call(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := "销量趋势\n[image: image/png, 9 bytes]\n[resource: report.pdf <file:///report.pdf>] 完整报告\n[resource: mem://note]\n备注内容"
	if out != want {
		t.Fatalf("out = %q\nwant  %q", out, want)
	}
	if out, err := toolNamed(t, tools, "stats").Call(ctx, nil); err != nil || out != `{"total":42}` {
		t.Fatalf("只有结构化结果时应给 JSON: %q %v", out, err)
	}
	if _, err := toolNamed(t, tools, "broken").Call(ctx, nil); err == nil || !strings.Contains(err.Error(), "[image: image/png") {
		t.Fatalf("IsError 结果也应带描述: %v", err)
	}
}

func TestContentHandlerAndOnResult(t *testing.T) {
	ctx := context.Background()
	sess := connectServer(t, ctx, mediaServer(), nil)
	var mu sync.Mutex
	var raw []string
	opts := []mcpagent.Option{
		mcpagent.WithContentHandler(func(_ context.Context, tool string, c mcp.Content) (string, error) {
			if img, ok := c.(*sdk.ImageContent); ok {
				return "https://cdn/" + tool + "." + strings.TrimPrefix(img.MIMEType, "image/"), nil
			}
			return "", nil
		}),
		mcpagent.WithOnResult(func(_ context.Context, tool string, res *mcp.CallToolResult) {
			mu.Lock()
			defer mu.Unlock()
			raw = append(raw, tool)
		}),
	}
	cat := mcpagent.NewCatalog(opts...)
	cat.Add("media", sess)
	call := toolNamed(t, cat.Tools(), mcpagent.CallToolName)
	out, err := call.Call(ctx, json.RawMessage(`{"server":"media","tool":"chart"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "https://cdn/chart.png") || !strings.Contains(out, "[resource: report.pdf") {
		t.Fatalf("自定义转换 + 其余默认描述: %q", out)
	}
	if len(raw) != 1 || raw[0] != "chart" {
		t.Fatalf("OnResult = %v", raw)
	}

	failing := mcpagent.WithContentHandler(func(context.Context, string, mcp.Content) (string, error) { return "", errors.New("upload failed") })
	tool := mcpagent.ToolFrom(sess, &mcp.Tool{Name: "chart"}, failing)
	if _, err := tool.Call(ctx, nil); err == nil || !strings.Contains(err.Error(), "upload failed") {
		t.Fatalf("转换失败应报错: %v", err)
	}
}

func agentServer(r *agent.Runner, opts ...mcpagent.ServeOption) *mcp.Server {
	srv := mcp.NewServer("agents", "1")
	opts = append([]mcpagent.ServeOption{mcpagent.WithRequest(func(_ context.Context, in string) llm.Request {
		return llm.Request{Model: "m", Messages: []llm.Message{{Role: llm.User, Content: in}}}
	})}, opts...)
	mcpagent.ServeAgent(srv, r, opts...)
	return srv
}

func callAgent(t *testing.T, ctx context.Context, sess *mcp.ClientSession, input string, progressToken any) *mcp.CallToolResult {
	t.Helper()
	params := &sdk.CallToolParams{Name: "helper", Arguments: map[string]any{"input": input}}
	if progressToken != nil {
		params.SetProgressToken(progressToken)
	}
	res, err := sess.CallTool(ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func textResult(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

func TestServeAgent(t *testing.T) {
	ctx := context.Background()
	lookup := agent.Func("lookup", "查询", nil, func(context.Context, json.RawMessage) (string, error) { return "晴", nil })
	fc := &scriptedClient{steps: []*llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "lookup", Arguments: json.RawMessage(`{}`)}}},
		{Content: "明天晴"},
	}}
	r := &agent.Runner{Name: "helper", Description: "天气助手", Client: fc, Tools: []agent.Tool{lookup}}

	var mu sync.Mutex
	var progress []string
	sess := connectServer(t, ctx, agentServer(r), &sdk.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, req *sdk.ProgressNotificationClientRequest) {
			mu.Lock()
			defer mu.Unlock()
			progress = append(progress, req.Params.Message)
		},
	})
	lt, err := sess.ListTools(ctx, nil)
	if err != nil || len(lt.Tools) != 1 || lt.Tools[0].Name != "helper" || lt.Tools[0].Description != "天气助手" {
		t.Fatalf("tools = %+v err=%v", lt, err)
	}
	res := callAgent(t, ctx, sess, "明天天气?", "p1")
	if res.IsError || textResult(res) != "明天晴" {
		t.Fatalf("res = %+v", res)
	}
	if fc.last.Messages[0].Content != "明天天气?" {
		t.Fatalf("input 应成为用户消息: %+v", fc.last.Messages)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(progress) != 1 || progress[0] != "完成工具调用 lookup" {
		t.Fatalf("progress = %v", progress)
	}
}

func TestServeAgentPause(t *testing.T) {
	ctx := context.Background()
	newRunner := func() *agent.Runner {
		del := agent.Func("delete_user", "删除用户", nil, func(context.Context, json.RawMessage) (string, error) { return "deleted", nil })
		del.Permission = agent.PermitAsk
		return &agent.Runner{Name: "helper", Client: &scriptedClient{steps: []*llm.Response{
			{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "delete_user", Arguments: json.RawMessage(`{ "id": 7 }`)}}},
			{Content: "已删除"},
		}}, Tools: []agent.Tool{del}}
	}

	sess := connectServer(t, ctx, agentServer(newRunner()), nil)
	res := callAgent(t, ctx, sess, "删掉 7 号", nil)
	if !res.IsError || !strings.Contains(textResult(res), `delete_user({"id":7})`) {
		t.Fatalf("无决议应返回错误结果: %+v", textResult(res))
	}

	var asked []string
	approve := mcpagent.WithAutoResolve(func(_ context.Context, reqs []agent.Requirement) []agent.Resolution {
		out := make([]agent.Resolution, len(reqs))
		for i, r := range reqs {
			asked = append(asked, r.ToolCall.Name)
			out[i] = agent.Resolution{ID: r.ID, Approved: true}
		}
		return out
	}, 0)
	sess = connectServer(t, ctx, agentServer(newRunner(), approve), nil)
	res = callAgent(t, ctx, sess, "删掉 7 号", nil)
	if res.IsError || textResult(res) != "已删除" || len(asked) != 1 {
		t.Fatalf("自动决议后应完成: %q asked=%v", textResult(res), asked)
	}

	res = callAgent(t, ctx, sess, "  ", nil)
	if !res.IsError {
		t.Fatal("空 input 应报错")
	}
}
