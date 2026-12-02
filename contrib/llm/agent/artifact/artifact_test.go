package artifact_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"regexp"
	"strings"
	"testing"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/llm/agent/artifact"
)

var idRe = regexp.MustCompile(`art_[0-9a-f]{24}`)

func bigTool(out string) agent.Tool {
	return agent.Func("dump", "输出大量文本", nil, func(context.Context, json.RawMessage) (string, error) {
		return out, nil
	})
}

func call(t *testing.T, tool agent.Tool, args any) string {
	t.Helper()
	b, _ := json.Marshal(args)
	out, err := tool.Call(context.Background(), b)
	if err != nil {
		t.Fatalf("%s: %v", tool.Def.Name, err)
	}
	return out
}

func corpus() string {
	var sb strings.Builder
	for i := 0; i < 2000; i++ {
		fmt.Fprintf(&sb, "line %04d 日志内容\n", i)
	}
	sb.WriteString("NEEDLE 在这里\n")
	return sb.String()
}

func TestOffload_SmallOutputUntouched(t *testing.T) {
	off := &artifact.Offloader{}
	tool := off.Wrap(bigTool("short"))[0]
	if got := call(t, tool, nil); got != "short" {
		t.Fatalf("got %q", got)
	}
}

func TestOffload_PreviewAndRead(t *testing.T) {
	text := corpus()
	off := &artifact.Offloader{PreviewBytes: 200, MaxReadBytes: 100}
	tool := off.Wrap(bigTool(text))[0]
	preview := call(t, tool, nil)
	if len(preview) > 600 {
		t.Fatalf("preview too long: %d bytes", len(preview))
	}
	id := idRe.FindString(preview)
	if id == "" || !strings.HasPrefix(preview, "[工具 dump 输出过大") || !strings.HasSuffix(preview, "NEEDLE 在这里\n") {
		t.Fatalf("unexpected preview: %q", preview)
	}

	tools := off.Tools()
	read, search := tools[0], tools[1]

	// 分段读完应拼回原文,且每段都是合法 UTF-8
	var sb strings.Builder
	offset := 0
	for {
		var res struct {
			Content    string `json:"content"`
			Total      int    `json:"total"`
			NextOffset *int   `json:"next_offset"`
		}
		if err := json.Unmarshal([]byte(call(t, read, map[string]any{"id": id, "offset": offset})), &res); err != nil {
			t.Fatal(err)
		}
		if len(res.Content) > 100 {
			t.Fatalf("chunk %d bytes exceeds MaxReadBytes", len(res.Content))
		}
		sb.WriteString(res.Content)
		if res.NextOffset == nil {
			break
		}
		offset = *res.NextOffset
	}
	if sb.String() != text {
		t.Fatal("reassembled content differs from original")
	}

	// 偏移落在多字节字符中间时向后对齐
	var mid struct {
		Offset  int    `json:"offset"`
		Content string `json:"content"`
	}
	i := strings.Index(text, "日") + 1
	_ = json.Unmarshal([]byte(call(t, read, map[string]any{"id": id, "offset": i, "length": 1})), &mid)
	if mid.Offset != i+2 || mid.Content != "志" {
		t.Fatalf("mid-rune read = %+v", mid)
	}

	var sr struct {
		Matches []struct {
			Offset  int    `json:"offset"`
			Line    int    `json:"line"`
			Excerpt string `json:"excerpt"`
		} `json:"matches"`
		Truncated bool `json:"truncated"`
	}
	_ = json.Unmarshal([]byte(call(t, search, map[string]any{"id": id, "query": "NEEDLE", "context": 4})), &sr)
	if len(sr.Matches) != 1 || sr.Matches[0].Line != 2001 || sr.Matches[0].Offset != strings.Index(text, "NEEDLE") {
		t.Fatalf("search = %+v", sr)
	}
	if !strings.Contains(sr.Matches[0].Excerpt, "NEEDLE 在") {
		t.Fatalf("excerpt = %q", sr.Matches[0].Excerpt)
	}

	_ = json.Unmarshal([]byte(call(t, search, map[string]any{"id": id, "query": "line 1", "max_matches": 3})), &sr)
	if len(sr.Matches) != 3 || !sr.Truncated || sr.Matches[2].Line != 1003 {
		t.Fatalf("limited search = %+v", sr)
	}
}

func TestOffload_UnknownID(t *testing.T) {
	off := &artifact.Offloader{}
	b, _ := json.Marshal(map[string]any{"id": "art_missing"})
	if _, err := off.Tools()[0].Call(context.Background(), b); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("err = %v", err)
	}
}

func TestMemoryStore_Evicts(t *testing.T) {
	ctx := context.Background()
	s := artifact.NewMemoryStore(10)
	_ = s.Put(ctx, "a", []byte("123456"))
	_ = s.Put(ctx, "b", []byte("123456"))
	if _, err := s.Get(ctx, "a"); !errors.Is(err, artifact.ErrNotFound) {
		t.Fatalf("a should be evicted, err = %v", err)
	}
	if _, err := s.Get(ctx, "b"); err != nil {
		t.Fatal(err)
	}
}

// scripted 依次返回预设回复,并记录每次请求。
type scripted struct {
	steps []*llm.Response
	reqs  []llm.Request
}

func (s *scripted) Generate(_ context.Context, req llm.Request) (*llm.Response, error) {
	s.reqs = append(s.reqs, req)
	r := s.steps[0]
	s.steps = s.steps[1:]
	return r, nil
}

func (s *scripted) Stream(context.Context, llm.Request) iter.Seq2[llm.Chunk, error] {
	return func(func(llm.Chunk, error) bool) {}
}

func TestOffload_WithRunner(t *testing.T) {
	text := corpus()
	off := &artifact.Offloader{}
	sc := &scripted{steps: []*llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "dump"}}},
		{Content: "done"},
	}}
	r := &agent.Runner{Client: sc, Tools: append(off.Wrap(bigTool(text)), off.Tools()...)}
	if _, err := agent.CollectOutcome(r.Run(context.Background(), llm.Request{Model: "m"})).Final(); err != nil {
		t.Fatal(err)
	}
	msgs := sc.reqs[1].Messages
	toolMsg := msgs[len(msgs)-1]
	if toolMsg.Role != llm.Tool || len(toolMsg.Content) >= len(text) || idRe.FindString(toolMsg.Content) == "" {
		t.Fatalf("tool message not offloaded: %d bytes", len(toolMsg.Content))
	}
	var names []string
	for _, d := range sc.reqs[0].Tools {
		names = append(names, d.Name)
	}
	if strings.Join(names, ",") != "dump,read_artifact,search_artifact" {
		t.Fatalf("tools = %v", names)
	}
}
