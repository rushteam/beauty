package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/llm/agent/compaction"
)

func userMsg(s string) []llm.Message { return []llm.Message{{Role: llm.User, Content: s}} }

func TestOutputSchema_RetryThenPass(t *testing.T) {
	fc := &fakeClient{steps: []*llm.Response{
		{Content: "这不是 JSON"},
		{Content: "```json\n{\"n\":3}\n```"},
	}}
	r := &agent.Runner{
		Client:       fc,
		OutputSchema: json.RawMessage(`{"type":"object","required":["n"],"properties":{"n":{"type":"integer"}}}`),
	}
	out := agent.CollectOutcome(r.Run(context.Background(), llm.Request{Model: "m", Messages: userMsg("go")}))
	if _, err := out.Final(); err != nil {
		t.Fatalf("final: %v", err)
	}
	if fc.genCalls != 2 {
		t.Fatalf("genCalls = %d, want 2", fc.genCalls)
	}
	last := fc.lastReq.Messages[len(fc.lastReq.Messages)-1]
	if last.Role != llm.User || !strings.Contains(last.Content, "输出不符合要求") {
		t.Fatalf("feedback message not sent back to model: %+v", last)
	}
}

func TestOutputSchema_ExhaustedRetries(t *testing.T) {
	fc := &fakeClient{steps: []*llm.Response{{Content: `{"n":"x"}`}, {Content: `{"n":"y"}`}}}
	r := &agent.Runner{
		Client:        fc,
		OutputSchema:  json.RawMessage(`{"type":"object","properties":{"n":{"type":"integer"}}}`),
		OutputRetries: 1,
	}
	out := agent.CollectOutcome(r.Run(context.Background(), llm.Request{Model: "m", Messages: userMsg("go")}))
	if out.Status != agent.StatusError {
		t.Fatalf("status = %s, want error", out.Status)
	}
	if !errors.Is(out.Err, agent.ErrOutputSchema) {
		t.Fatalf("err = %v, want ErrOutputSchema", out.Err)
	}
	if fc.genCalls != 2 {
		t.Fatalf("genCalls = %d, want 2 (1 + 1 retry)", fc.genCalls)
	}
}

func TestOutputSchema_NegativeRetriesFailFast(t *testing.T) {
	fc := &fakeClient{steps: []*llm.Response{{Content: "nope"}}}
	r := &agent.Runner{
		Client:        fc,
		OutputSchema:  json.RawMessage(`{"type":"object"}`),
		OutputRetries: -1,
	}
	out := agent.CollectOutcome(r.Run(context.Background(), llm.Request{Model: "m", Messages: userMsg("go")}))
	if !errors.Is(out.Err, agent.ErrOutputSchema) || fc.genCalls != 1 {
		t.Fatalf("err = %v, genCalls = %d", out.Err, fc.genCalls)
	}
}

func TestValidateToolArgs_RejectsBeforeCall(t *testing.T) {
	calls := 0
	tool := agent.Func("search", "搜索", json.RawMessage(`{"type":"object","required":["q"],"properties":{"q":{"type":"string"}}}`),
		func(context.Context, json.RawMessage) (string, error) {
			calls++
			return "ok", nil
		})
	fc := &fakeClient{steps: []*llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "search", Arguments: json.RawMessage(`{"q":42}`)}}},
		{Content: "done"},
	}}
	r := &agent.Runner{Client: fc, Tools: []agent.Tool{tool}, ValidateToolArgs: true}
	out := agent.CollectOutcome(r.Run(context.Background(), llm.Request{Model: "m", Messages: userMsg("go")}))
	if _, err := out.Final(); err != nil {
		t.Fatalf("final: %v", err)
	}
	if calls != 0 {
		t.Fatalf("tool was called %d times despite invalid args", calls)
	}
	var toolResult string
	for _, m := range fc.lastReq.Messages {
		if m.Role == llm.Tool {
			toolResult = m.Content
		}
	}
	if !strings.Contains(toolResult, "invalid arguments") || !strings.Contains(toolResult, "$.q") {
		t.Fatalf("tool result should explain the failure, got %q", toolResult)
	}
}

func TestValidateToolArgs_OffByDefault(t *testing.T) {
	calls := 0
	tool := agent.Func("search", "搜索", json.RawMessage(`{"type":"object","required":["q"]}`),
		func(context.Context, json.RawMessage) (string, error) {
			calls++
			return "ok", nil
		})
	fc := &fakeClient{steps: []*llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "search", Arguments: json.RawMessage(`{}`)}}},
		{Content: "done"},
	}}
	r := &agent.Runner{Client: fc, Tools: []agent.Tool{tool}}
	agent.CollectOutcome(r.Run(context.Background(), llm.Request{Model: "m", Messages: userMsg("go")}))
	if calls != 1 {
		t.Fatalf("without ValidateToolArgs the tool should run, calls = %d", calls)
	}
}

// growing 每次压缩都让上下文变长:属于停滞。
func growing() compaction.Strategy {
	return compaction.StrategyFunc(func(_ context.Context, msgs []llm.Message) ([]llm.Message, error) {
		out := append([]llm.Message(nil), msgs...)
		out[0].Content += " (pad)"
		return out, nil
	})
}

func TestCompactionStall_TripsAfterLimit(t *testing.T) {
	tool := agent.Func("noop", "", nil, func(context.Context, json.RawMessage) (string, error) { return "ok", nil })
	fc := &fakeClient{steps: []*llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "1", Name: "noop"}}},
		{ToolCalls: []llm.ToolCall{{ID: "2", Name: "noop"}}},
		{ToolCalls: []llm.ToolCall{{ID: "3", Name: "noop"}}},
		{Content: "done"},
	}}
	r := &agent.Runner{Client: fc, Tools: []agent.Tool{tool}, Compaction: growing(), CompactionStallLimit: 2}
	out := agent.CollectOutcome(r.Run(context.Background(), llm.Request{Model: "m", Messages: userMsg("go")}))
	if !errors.Is(out.Err, compaction.ErrCompactionStalled) {
		t.Fatalf("err = %v, want ErrCompactionStalled", out.Err)
	}
	if fc.genCalls >= 4 {
		t.Fatalf("run kept going after the stall: genCalls = %d", fc.genCalls)
	}
}

func TestCompactionStall_UnchangedAndShrinkingDoNotTrip(t *testing.T) {
	tool := agent.Func("noop", "", nil, func(context.Context, json.RawMessage) (string, error) { return "ok", nil })
	fc := &fakeClient{steps: []*llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "1", Name: "noop"}}},
		{ToolCalls: []llm.ToolCall{{ID: "2", Name: "noop"}}},
		{Content: "done"},
	}}
	identity := compaction.StrategyFunc(func(_ context.Context, msgs []llm.Message) ([]llm.Message, error) {
		return msgs, nil
	})
	r := &agent.Runner{Client: fc, Tools: []agent.Tool{tool}, Compaction: identity, CompactionStallLimit: 1}
	out := agent.CollectOutcome(r.Run(context.Background(), llm.Request{Model: "m", Messages: userMsg("go")}))
	if _, err := out.Final(); err != nil {
		t.Fatalf("unchanged compaction must not trip the guard: %v", err)
	}
}
