package agent_test

import (
	"context"
	"strings"
	"testing"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
)

type recordingClient struct {
	fakeClient
	reqs []llm.Request
}

func (c *recordingClient) Generate(ctx context.Context, req llm.Request) (*llm.Response, error) {
	c.reqs = append(c.reqs, req)
	return c.fakeClient.Generate(ctx, req)
}

func TestMailbox_InjectAtTail(t *testing.T) {
	mb := agent.NewMailbox(4)
	rc := &recordingClient{fakeClient: fakeClient{steps: []*llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "echo"}}},
		{Content: "done"},
	}}}
	r := &agent.Runner{Client: rc, Tools: []agent.Tool{echoTool()}, Mailbox: mb}

	mb.Inject("一次性上下文")
	mb.InjectPersistent("持久上下文")

	out := agent.CollectOutcome(r.Run(context.Background(), llm.Request{
		Model:    "m",
		System:   "基础系统提示",
		Messages: []llm.Message{{Role: llm.User, Content: "hi"}},
	}))
	if _, err := out.Final(); err != nil {
		t.Fatal(err)
	}
	if len(rc.reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(rc.reqs))
	}
	for i, req := range rc.reqs {
		if req.System != "基础系统提示" {
			t.Errorf("step%d system = %q, want unchanged", i+1, req.System)
		}
	}

	// step 1:末条是 user,提醒并入该条
	first := rc.reqs[0].Messages
	if len(first) != 1 {
		t.Fatalf("step1 messages = %d, want 1", len(first))
	}
	want1 := "hi\n\n<system-reminder>\n持久上下文\n一次性上下文\n</system-reminder>"
	if first[0].Content != want1 {
		t.Errorf("step1 tail = %q, want %q", first[0].Content, want1)
	}

	// step 2:末条是 tool 结果,追加一条 user;一次性内容已消费
	second := rc.reqs[1].Messages
	last := second[len(second)-1]
	if last.Role != llm.User || last.Content != "<system-reminder>\n持久上下文\n</system-reminder>" {
		t.Errorf("step2 tail = %+v", last)
	}
	if second[0].Content != "hi" {
		t.Errorf("step2 first user message = %q, want original", second[0].Content)
	}

	for _, m := range out.Messages {
		if strings.Contains(m.Content, "system-reminder") {
			t.Fatalf("reminder leaked into history: %+v", m)
		}
	}
}

func TestMailbox_Nil(t *testing.T) {
	fc := &fakeClient{steps: []*llm.Response{{Content: "ok"}}}
	r := &agent.Runner{Client: fc}
	out := agent.CollectOutcome(r.Run(context.Background(), llm.Request{Model: "m"}))
	if _, err := out.Final(); err != nil {
		t.Fatal(err)
	}
}
