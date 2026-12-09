package rag_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/llm/agent/agenttest"
	"github.com/rushteam/beauty/contrib/llm/agent/memory"
	"github.com/rushteam/beauty/contrib/llm/agent/rag"
)

var corpus = map[string][]rag.Document{
	"怎么退款": {
		{ID: "a", Title: "退款政策", Source: "kb/refund.md", Content: "支持七天无理由退款"},
		{ID: "b", Title: "退款时效", Content: "退款 1-3 个工作日到账"},
	},
	"退款多久到账": {
		{ID: "b", Title: "退款时效", Content: "退款 1-3 个工作日到账"},
		{ID: "c", Source: "https://help/bank", Content: "部分银行会延迟"},
	},
}

func retriever() rag.Retriever {
	return rag.RetrieverFunc(func(_ context.Context, q string, topK int) ([]rag.Document, error) {
		docs := slices.Clone(corpus[q])
		return docs[:min(topK, len(docs))], nil
	})
}

func userReq(q string) llm.Request {
	return llm.Request{Model: "m", Messages: []llm.Message{{Role: llm.User, Content: q}}}
}

func TestInjectAndSearchShareRefs(t *testing.T) {
	var mu sync.Mutex
	var seen []rag.Document
	p := rag.New(retriever(), rag.WithSearchTool("", ""), rag.WithOnRetrieve(func(_ context.Context, _ string, docs []rag.Document) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, docs...)
	}))

	turns := agenttest.NewResponseBuilder(func(_ context.Context, req llm.Request) {
		ctx := req.Messages[len(req.Messages)-1].Content
		if !strings.HasPrefix(ctx, rag.DefaultHeader) || !strings.Contains(ctx, "[1] 退款政策 (kb/refund.md)\n支持七天无理由退款") ||
			!strings.Contains(ctx, "[2] 退款时效\n") {
			t.Errorf("注入内容 = %q", ctx)
		}
		if len(req.Tools) != 1 || req.Tools[0].Name != "search_knowledge" {
			t.Errorf("tools = %+v", req.Tools)
		}
	}).AddToolCall("c1", "search_knowledge", `{"query":"退款多久到账"}`).
		NewTurn(func(_ context.Context, req llm.Request) {
			res := req.Messages[len(req.Messages)-1].Content
			if !strings.Contains(res, "[2] 退款时效") || !strings.Contains(res, "[3] https://help/bank") {
				t.Errorf("工具结果应沿用编号: %q", res)
			}
		}).AddText("1-3 个工作日到账 [2],个别银行更慢 [3]").Build()

	r := agenttest.NewRunner(turns)
	r.ContextProvs = []agent.ContextProvider{p}
	resp, err := agent.CollectOutcome(r.Run(context.Background(), userReq("怎么退款"))).Final()
	if err != nil {
		t.Fatal(err)
	}
	if got := rag.Cited(resp.Content); !slices.Equal(got, []int{2, 3}) {
		t.Fatalf("Cited = %v", got)
	}
	var ids []string
	for _, d := range seen {
		ids = append(ids, d.ID+":"+string(rune('0'+d.Ref)))
	}
	if !slices.Equal(ids, []string{"a:1", "b:2", "c:3"}) {
		t.Fatalf("OnRetrieve 只应回调首次出现的文档: %v", ids)
	}
}

func TestFiltersAndTruncate(t *testing.T) {
	r := rag.RetrieverFunc(func(context.Context, string, int) ([]rag.Document, error) {
		return []rag.Document{
			{Content: "高相关的一段很长的内容", Score: 0.9},
			{Content: "低相关", Score: 0.1},
			{Content: "  "},
			{Content: "无分数"},
		}, nil
	})
	msgs, tools, err := rag.New(r, rag.WithMinScore(0.5), rag.WithMaxDocChars(3), rag.WithHeader("H")).
		Invoking(context.Background(), &llm.Request{Messages: []llm.Message{{Role: llm.User, Content: "q"}}})
	if err != nil || len(tools) != 0 || len(msgs) != 1 {
		t.Fatalf("msgs=%v tools=%v err=%v", msgs, tools, err)
	}
	if want := "H\n\n[1]\n高相关…\n\n[2]\n无分数"; msgs[0].Content != want {
		t.Fatalf("content = %q, want %q", msgs[0].Content, want)
	}
	if msgs[0].Source != llm.SourceContext {
		t.Fatal("应标记为 SourceContext")
	}
}

func TestQuerySkipsInjectedContext(t *testing.T) {
	var queries []string
	r := rag.RetrieverFunc(func(_ context.Context, q string, _ int) ([]rag.Document, error) {
		queries = append(queries, q)
		return nil, nil
	})
	req := &llm.Request{Messages: []llm.Message{
		{Role: llm.User, Content: "真正的问题"},
		{Role: llm.User, Content: "别的 provider 注入的", Source: llm.SourceContext},
	}}
	msgs, _, err := rag.New(r).Invoking(context.Background(), req)
	if err != nil || msgs != nil || !slices.Equal(queries, []string{"真正的问题"}) {
		t.Fatalf("msgs=%v queries=%v err=%v", msgs, queries, err)
	}
}

func TestRetrieveErrors(t *testing.T) {
	boom := errors.New("es down")
	r := rag.RetrieverFunc(func(context.Context, string, int) ([]rag.Document, error) { return nil, boom })
	req := &llm.Request{Messages: []llm.Message{{Role: llm.User, Content: "q"}}}
	if _, _, err := rag.New(r).Invoking(context.Background(), req); !errors.Is(err, boom) {
		t.Fatalf("默认应失败: %v", err)
	}
	var got error
	msgs, _, err := rag.New(r, rag.WithOnError(func(_ context.Context, err error) { got = err })).Invoking(context.Background(), req)
	if err != nil || msgs != nil || !errors.Is(got, boom) {
		t.Fatalf("WithOnError 应降级: msgs=%v err=%v got=%v", msgs, err, got)
	}
}

func TestToolOnlyWithMemory(t *testing.T) {
	store := memory.NewMemoryStore()
	ctx := context.Background()
	_ = store.Add(ctx, &memory.Item{ID: "x", UserID: "u1", Content: "用户偏好深色模式", Meta: map[string]string{"title": "偏好"}})
	_ = store.Add(ctx, &memory.Item{ID: "y", UserID: "u2", Content: "别人的深色模式偏好"})

	msgs, tools, err := rag.New(rag.FromMemory(store, "u1"), rag.WithoutAutoInject()).Invoking(ctx, &llm.Request{Messages: []llm.Message{{Role: llm.User, Content: "深色模式"}}})
	if err != nil || msgs != nil || len(tools) != 1 {
		t.Fatalf("只提供工具: msgs=%v tools=%d err=%v", msgs, len(tools), err)
	}
	out, err := tools[0].Call(ctx, []byte(`{"query":"深色模式"}`))
	if err != nil || out != "[1] 偏好\n用户偏好深色模式" {
		t.Fatalf("out=%q err=%v", out, err)
	}
	if out, _ := tools[0].Call(ctx, []byte(`{"query":"无关"}`)); out != "未找到相关资料" {
		t.Fatalf("out=%q", out)
	}
	if _, err := tools[0].Call(ctx, []byte(`{"query":" "}`)); err == nil {
		t.Fatal("空查询应报错")
	}
}

func TestCited(t *testing.T) {
	cases := map[string][]int{
		"见 [1][2],另见 [1]":    {1, 2},
		"多处 [3, 1] 与 [2,4]":  {3, 1, 2, 4},
		"全角 [5，6]":           {5, 6},
		"不是引用 [a] [0] [] 文本": nil,
	}
	for in, want := range cases {
		if got := rag.Cited(in); !slices.Equal(got, want) {
			t.Errorf("Cited(%q) = %v, want %v", in, got, want)
		}
	}
}
