package mcpagent_test

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/mcp"
	"github.com/rushteam/beauty/contrib/mcpagent"
)

type textIn struct {
	S string `json:"s"`
}

func textServer() *mcp.Server {
	s := mcp.NewServer("text", "1.0.0")
	mcp.AddTool(s, &mcp.Tool{Name: "upper", Description: "把文本转成大写"},
		func(_ context.Context, _ *mcp.CallToolRequest, in textIn) (*mcp.CallToolResult, any, error) {
			return mcp.Text(strings.ToUpper(in.S)), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "count", Description: "统计 add 之类关键字出现次数"},
		func(_ context.Context, _ *mcp.CallToolRequest, in textIn) (*mcp.CallToolResult, any, error) {
			return mcp.Text(strconv.Itoa(len(in.S))), nil, nil
		})
	return s
}

func connect(t *testing.T, ctx context.Context, s *mcp.Server) *mcp.ClientSession {
	t.Helper()
	clientT, serverT := sdk.NewInMemoryTransports()
	go func() { _ = s.Run(ctx, serverT) }()
	sess, err := mcp.Connect(ctx, "client", clientT)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess
}

func newCatalog(t *testing.T, ctx context.Context) (*mcpagent.Catalog, *mcp.Server) {
	calc := addServer()
	cat := mcpagent.NewCatalog()
	cat.Add("calc", connect(t, ctx, calc))
	cat.Add("text", connect(t, ctx, textServer()))
	return cat, calc
}

func invoke(t *testing.T, tool agent.Tool, args string) string {
	t.Helper()
	out, err := tool.Call(context.Background(), json.RawMessage(args))
	if err != nil {
		t.Fatalf("%s(%s): %v", tool.Def.Name, args, err)
	}
	return out
}

type hits struct {
	Results []struct {
		Server string `json:"server"`
		Tool   string `json:"tool"`
	} `json:"results"`
	Total int `json:"total"`
}

func search(t *testing.T, tool agent.Tool, args string) hits {
	t.Helper()
	var h hits
	if err := json.Unmarshal([]byte(invoke(t, tool, args)), &h); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestCatalog_SearchDescribeCall(t *testing.T) {
	ctx := t.Context()
	cat, _ := newCatalog(t, ctx)
	tools := cat.Tools()
	searchT, describeT, callT := tools[0], tools[1], tools[2]

	all := search(t, searchT, `{}`)
	if all.Total != 3 {
		t.Fatalf("list all = %+v", all)
	}

	// 名称命中排在描述命中之前
	h := search(t, searchT, `{"query":"ADD"}`)
	if h.Total != 2 || h.Results[0].Server != "calc" || h.Results[0].Tool != "add" || h.Results[1].Tool != "count" {
		t.Fatalf("search add = %+v", h)
	}
	if h := search(t, searchT, `{"query":"add","server":"text"}`); h.Total != 1 || h.Results[0].Tool != "count" {
		t.Fatalf("scoped search = %+v", h)
	}
	if h := search(t, searchT, `{"limit":1}`); len(h.Results) != 1 || h.Total != 3 {
		t.Fatalf("limited search = %+v", h)
	}

	desc := invoke(t, describeT, `{"server":"calc","tool":"add"}`)
	if !strings.Contains(desc, `"input_schema"`) || !strings.Contains(desc, `"a"`) {
		t.Fatalf("describe = %s", desc)
	}

	if out := invoke(t, callT, `{"server":"calc","tool":"add","arguments":{"a":2,"b":3}}`); out != "5" {
		t.Fatalf("call = %q", out)
	}
	if out := invoke(t, callT, `{"server":"text","tool":"upper","arguments":{"s":"hi"}}`); out != "HI" {
		t.Fatalf("call = %q", out)
	}
}

func TestCatalog_Errors(t *testing.T) {
	ctx := t.Context()
	cat, _ := newCatalog(t, ctx)
	tools := cat.Tools()
	cases := []struct {
		tool agent.Tool
		args string
	}{
		{tools[0], `{"server":"nope"}`},
		{tools[1], `{"server":"calc","tool":"nope"}`},
		{tools[2], `{"server":"nope","tool":"add"}`},
	}
	for _, c := range cases {
		if _, err := c.tool.Call(ctx, json.RawMessage(c.args)); err == nil {
			t.Errorf("%s(%s) should fail", c.tool.Def.Name, c.args)
		}
	}
}

func TestCatalog_Invalidate(t *testing.T) {
	ctx := t.Context()
	cat, calc := newCatalog(t, ctx)
	searchT := cat.Tools()[0]
	if h := search(t, searchT, `{"query":"mul"}`); h.Total != 0 {
		t.Fatalf("unexpected hit: %+v", h)
	}
	mcp.AddTool(calc, &mcp.Tool{Name: "mul", Description: "两数相乘"},
		func(_ context.Context, _ *mcp.CallToolRequest, in addIn) (*mcp.CallToolResult, any, error) {
			return mcp.Text(strconv.Itoa(in.A * in.B)), nil, nil
		})
	if h := search(t, searchT, `{"query":"mul"}`); h.Total != 0 {
		t.Fatalf("cached list should not see new tool yet: %+v", h)
	}
	cat.Invalidate("calc")
	if h := search(t, searchT, `{"query":"mul"}`); h.Total != 1 {
		t.Fatalf("after invalidate = %+v", h)
	}
}

func TestCatalog_WithRunner(t *testing.T) {
	ctx := t.Context()
	cat, _ := newCatalog(t, ctx)
	fc := &scriptedClient{steps: []*llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "mcp_call", Arguments: json.RawMessage(`{"server":"calc","tool":"add","arguments":{"a":4,"b":5}}`)}}},
		{Content: "9"},
	}}
	r := &agent.Runner{Client: fc, Tools: cat.Tools()}
	if _, err := agent.CollectOutcome(r.Run(ctx, llm.Request{Model: "m"})).Final(); err != nil {
		t.Fatal(err)
	}
	msgs := fc.last.Messages
	if tail := msgs[len(msgs)-1]; tail.Role != llm.Tool || tail.Content != "9" {
		t.Fatalf("tool result = %+v", tail)
	}
	if n := len(fc.last.Tools); n != 3 {
		t.Fatalf("model should see 3 meta tools, got %d", n)
	}
}
