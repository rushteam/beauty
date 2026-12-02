package inbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/llm/agent/inbox"
)

func newBoxes(store inbox.Store) (alice, bob *inbox.Box) {
	return &inbox.Box{Store: store, Owner: "alice"}, &inbox.Box{Store: store, Owner: "bob"}
}

func TestBox_SendReadComplete(t *testing.T) {
	ctx := context.Background()
	alice, bob := newBoxes(inbox.NewMemoryStore())

	m, err := alice.Send(ctx, inbox.Outgoing{To: "bob", Subject: "review", Body: "please review PR"})
	if err != nil {
		t.Fatal(err)
	}
	if m.Delivery != inbox.Queued || m.Status != inbox.Pending || m.Revision != 1 {
		t.Fatalf("sent = %+v", m)
	}
	if _, err := alice.Read(ctx, m.ID); !errors.Is(err, inbox.ErrNotFound) {
		t.Fatalf("sender reading recipient's message: %v", err)
	}
	got, err := bob.Read(ctx, m.ID)
	if err != nil || got.Body != "please review PR" || got.ReadAt.IsZero() {
		t.Fatalf("read = %+v, %v", got, err)
	}
	if err := bob.Complete(ctx, inbox.Ref{ID: m.ID, Revision: 2}); !errors.Is(err, inbox.ErrStale) {
		t.Fatalf("complete with wrong revision: %v", err)
	}
	if err := bob.Complete(ctx, m.Ref()); err != nil {
		t.Fatal(err)
	}
	if err := bob.Complete(ctx, m.Ref()); err != nil {
		t.Fatalf("completing twice should be idempotent: %v", err)
	}
	list, _ := bob.List(ctx, inbox.ListOptions{})
	if len(list) != 0 {
		t.Fatalf("open messages = %+v", list)
	}
	done, _ := bob.List(ctx, inbox.ListOptions{Status: inbox.Done})
	if len(done) != 1 {
		t.Fatalf("done messages = %+v", done)
	}
}

func TestBox_CompleteIsAtomic(t *testing.T) {
	ctx := context.Background()
	alice, bob := newBoxes(inbox.NewMemoryStore())
	a, _ := alice.Send(ctx, inbox.Outgoing{To: "bob", Body: "a"})
	b, _ := alice.Send(ctx, inbox.Outgoing{To: "bob", Body: "b"})
	if err := bob.Complete(ctx, a.Ref(), inbox.Ref{ID: b.ID, Revision: 9}); !errors.Is(err, inbox.ErrStale) {
		t.Fatalf("err = %v", err)
	}
	open, _ := bob.List(ctx, inbox.ListOptions{})
	if len(open) != 2 {
		t.Fatalf("batch partially applied: %+v", open)
	}
}

func TestBox_KeyReplacesPending(t *testing.T) {
	ctx := context.Background()
	alice, bob := newBoxes(inbox.NewMemoryStore())
	first, _ := alice.Send(ctx, inbox.Outgoing{To: "bob", Body: "progress 10%", Key: "progress"})
	second, err := alice.Send(ctx, inbox.Outgoing{To: "bob", Body: "progress 50%", Key: "progress"})
	if err != nil {
		t.Fatal(err)
	}
	if second.ID != first.ID || second.Revision != 2 {
		t.Fatalf("replace = %+v", second)
	}
	if err := bob.Complete(ctx, first.Ref()); !errors.Is(err, inbox.ErrStale) {
		t.Fatalf("completing replaced revision: %v", err)
	}

	// 已送达的不再替换,而是新发一条
	if err := bob.MarkDelivered(ctx, second.Ref()); err != nil {
		t.Fatal(err)
	}
	third, _ := alice.Send(ctx, inbox.Outgoing{To: "bob", Body: "progress 90%", Key: "progress"})
	if third.ID == first.ID {
		t.Fatal("delivered message must not be replaced")
	}
}

func TestBox_Limits(t *testing.T) {
	ctx := context.Background()
	store := inbox.NewMemoryStore()
	alice := &inbox.Box{Store: store, Owner: "alice", MaxBody: 8, MaxPendingPerPeer: 2, SendRate: 3, SendWindow: time.Hour}

	if _, err := alice.Send(ctx, inbox.Outgoing{To: "bob", Body: "123456789"}); !errors.Is(err, inbox.ErrLimit) {
		t.Fatalf("oversize body: %v", err)
	}
	if _, err := alice.Send(ctx, inbox.Outgoing{To: "alice", Body: "x"}); !errors.Is(err, inbox.ErrForbidden) {
		t.Fatalf("self send: %v", err)
	}
	if _, err := alice.Send(ctx, inbox.Outgoing{To: "bob", Body: "x", Delivery: "urgent"}); err == nil {
		t.Fatal("unknown delivery should fail")
	}
	for i := range 2 {
		if _, err := alice.Send(ctx, inbox.Outgoing{To: "bob", Body: fmt.Sprint(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := alice.Send(ctx, inbox.Outgoing{To: "bob", Body: "x"}); !errors.Is(err, inbox.ErrLimit) || !strings.Contains(err.Error(), "unfinished") {
		t.Fatalf("pending cap: %v", err)
	}
	if _, err := alice.Send(ctx, inbox.Outgoing{To: "carol", Body: "x"}); !errors.Is(err, inbox.ErrLimit) || !strings.Contains(err.Error(), "too fast") {
		t.Fatalf("rate limit: %v", err)
	}

	guarded := &inbox.Box{Store: store, Owner: "mallory", Authorize: func(_ context.Context, from, to string) error {
		return fmt.Errorf("%s may not message %s", from, to)
	}}
	if _, err := guarded.Send(ctx, inbox.Outgoing{To: "bob", Body: "x"}); !errors.Is(err, inbox.ErrForbidden) {
		t.Fatalf("authorize: %v", err)
	}
}

func TestBox_Defer(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1000, 0)
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	store := inbox.NewMemoryStore()
	alice := &inbox.Box{Store: store, Owner: "alice", Now: clock}
	bob := &inbox.Box{Store: store, Owner: "bob", Now: clock}

	m, _ := alice.Send(ctx, inbox.Outgoing{To: "bob", Body: "later"})
	_ = bob.MarkDelivered(ctx, m.Ref())
	d, err := bob.Defer(ctx, m.Ref(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != inbox.Pending || d.Revision != 2 {
		t.Fatalf("deferred = %+v", d)
	}
	if ready, _ := bob.Ready(ctx, 0); len(ready) != 0 {
		t.Fatalf("deferred message should not be ready: %+v", ready)
	}
	// 旧修订的回执不能把延后的消息标成已送达
	_ = bob.MarkDelivered(ctx, m.Ref())
	mu.Lock()
	now = now.Add(2 * time.Minute)
	mu.Unlock()
	if ready, _ := bob.Ready(ctx, 0); len(ready) != 1 || ready[0].Revision != 2 {
		t.Fatalf("ready after defer = %+v", ready)
	}
}

// ---- Provider / Worker ----

// scriptClient 按调用顺序回放 fn 的结果,记录每次请求。
type scriptClient struct {
	mu   sync.Mutex
	reqs []llm.Request
	fn   func(call int, req llm.Request) (*llm.Response, error)
}

func (c *scriptClient) Generate(_ context.Context, req llm.Request) (*llm.Response, error) {
	c.mu.Lock()
	c.reqs = append(c.reqs, req)
	call := len(c.reqs)
	c.mu.Unlock()
	return c.fn(call, req)
}

func (c *scriptClient) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Chunk, error] {
	return func(yield func(llm.Chunk, error) bool) {
		resp, err := c.Generate(ctx, req)
		if err != nil {
			yield(llm.Chunk{}, err)
			return
		}
		yield(llm.Chunk{Delta: resp.Content, ToolCalls: resp.ToolCalls}, nil)
	}
}

func (c *scriptClient) calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.reqs)
}

func (c *scriptClient) request(i int) llm.Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reqs[i]
}

func lastMessage(req llm.Request) llm.Message {
	return req.Messages[len(req.Messages)-1]
}

func hasTool(req llm.Request, name string) bool {
	for _, d := range req.Tools {
		if d.Name == name {
			return true
		}
	}
	return false
}

func TestProvider_DigestAndReceipt(t *testing.T) {
	ctx := context.Background()
	store := inbox.NewMemoryStore()
	alice, bob := newBoxes(store)
	long := strings.Repeat("长文", 500)
	m, _ := alice.Send(ctx, inbox.Outgoing{To: "bob", Subject: "hi", Body: long})

	p := &inbox.Provider{Box: bob, ExcerptBytes: 30}
	rc := &scriptClient{fn: func(int, llm.Request) (*llm.Response, error) { return &llm.Response{Content: "ok"}, nil }}
	r := &agent.Runner{Client: rc, Middlewares: []agent.AgentMiddleware{p.Middleware()}}

	out := agent.CollectOutcome(r.Run(ctx, llm.Request{Model: "m", Messages: []llm.Message{{Role: llm.User, Content: "hello"}}}))
	if _, err := out.Final(); err != nil {
		t.Fatal(err)
	}
	req := rc.request(0)
	tail := lastMessage(req)
	if tail.Source != llm.SourceContext || !strings.Contains(tail.Content, m.ID) || !strings.Contains(tail.Content, `from="alice"`) {
		t.Fatalf("digest = %+v", tail)
	}
	if strings.Contains(tail.Content, long) || len(tail.Content) > 600 {
		t.Fatalf("digest should only carry an excerpt, got %d bytes", len(tail.Content))
	}
	if req.Messages[0].Content != "hello" {
		t.Fatalf("digest must go after the user message: %+v", req.Messages)
	}
	if !hasTool(req, "message_read") || !hasTool(req, "message_complete") {
		t.Fatalf("tools = %+v", req.Tools)
	}
	got, _ := store.Get(ctx, m.ID)
	if got.Status != inbox.Delivered {
		t.Fatalf("status after done turn = %s", got.Status)
	}

	// 已送达的消息不再出现在下一轮摘要里
	_ = agent.CollectOutcome(r.Run(ctx, llm.Request{Model: "m", Messages: []llm.Message{{Role: llm.User, Content: "again"}}}))
	if strings.Contains(lastMessage(rc.request(1)).Content, "<inbox>") {
		t.Fatal("delivered message shown again")
	}
}

func TestProvider_FailedTurnKeepsPending(t *testing.T) {
	ctx := context.Background()
	store := inbox.NewMemoryStore()
	alice, bob := newBoxes(store)
	m, _ := alice.Send(ctx, inbox.Outgoing{To: "bob", Body: "x"})

	p := &inbox.Provider{Box: bob}
	rc := &scriptClient{fn: func(int, llm.Request) (*llm.Response, error) { return nil, errors.New("model down") }}
	r := &agent.Runner{Client: rc, Middlewares: []agent.AgentMiddleware{p.Middleware()}}
	out := agent.CollectOutcome(r.Run(ctx, llm.Request{Model: "m"}))
	if out.Status != agent.StatusError {
		t.Fatalf("status = %s", out.Status)
	}
	got, _ := store.Get(ctx, m.ID)
	if got.Status != inbox.Pending {
		t.Fatalf("failed turn must not commit receipt, status = %s", got.Status)
	}
}

func TestProvider_SteerMidRun(t *testing.T) {
	ctx := context.Background()
	store := inbox.NewMemoryStore()
	alice, bob := newBoxes(store)
	p := &inbox.Provider{Box: bob}

	var steerID string
	work := agent.Func("work", "", nil, func(ctx context.Context, _ json.RawMessage) (string, error) {
		m, err := alice.Send(ctx, inbox.Outgoing{To: "bob", Body: "stop, use plan B", Delivery: inbox.Steer})
		steerID = m.ID
		_, _ = alice.Send(ctx, inbox.Outgoing{To: "bob", Body: "fyi", Delivery: inbox.NextTurn})
		return "working", err
	})
	rc := &scriptClient{fn: func(call int, _ llm.Request) (*llm.Response, error) {
		if call == 1 {
			return &llm.Response{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "work"}}}, nil
		}
		return &llm.Response{Content: "switched"}, nil
	}}
	r := &agent.Runner{
		Client:      rc,
		Tools:       []agent.Tool{work},
		Middlewares: []agent.AgentMiddleware{p.Middleware()},
		Hooks:       agent.Hooks{BeforeModel: p.BeforeModel},
	}
	out := agent.CollectOutcome(r.Run(ctx, llm.Request{Model: "m", Messages: []llm.Message{{Role: llm.User, Content: "go"}}}))
	if _, err := out.Final(); err != nil {
		t.Fatal(err)
	}
	tail := lastMessage(rc.request(1))
	if !strings.Contains(tail.Content, steerID) || strings.Contains(tail.Content, "fyi") {
		t.Fatalf("step2 tail = %q", tail.Content)
	}
	got, _ := store.Get(ctx, steerID)
	if got.Status != inbox.Delivered {
		t.Fatalf("steer status = %s", got.Status)
	}
	if next, _ := bob.Ready(ctx, 0, inbox.NextTurn); len(next) != 1 {
		t.Fatalf("next_turn message should wait for next turn: %+v", next)
	}
}

// completeAll 是一个模型脚本:第一步对摘要里的所有消息调 message_complete,第二步结束。
func completeAll(bob *inbox.Box) func(int, llm.Request) (*llm.Response, error) {
	return func(_ int, req llm.Request) (*llm.Response, error) {
		if lastMessage(req).Role == llm.Tool {
			return &llm.Response{Content: "handled"}, nil
		}
		ready, _ := bob.List(context.Background(), inbox.ListOptions{})
		refs := make([]inbox.Ref, len(ready))
		for i, m := range ready {
			refs[i] = m.Ref()
		}
		args, _ := json.Marshal(map[string]any{"refs": refs})
		return &llm.Response{ToolCalls: []llm.ToolCall{{ID: "c", Name: "message_complete", Arguments: args}}}, nil
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestWorker_WakesOnQueued(t *testing.T) {
	store := inbox.NewMemoryStore()
	alice, bob := newBoxes(store)
	p := &inbox.Provider{Box: bob}
	rc := &scriptClient{fn: completeAll(bob)}
	// Runner 自己也挂了 Middleware:Worker 包裹后应透传,摘要只出现一次。
	r := &agent.Runner{Client: rc, Middlewares: []agent.AgentMiddleware{p.Middleware()}}
	w := &inbox.Worker{Provider: p, Agent: r, Request: llm.Request{Model: "m"}, Poll: time.Hour}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Start(ctx) }()

	_, _ = alice.Send(context.Background(), inbox.Outgoing{To: "bob", Body: "nextturn only", Delivery: inbox.NextTurn})
	time.Sleep(50 * time.Millisecond)
	if rc.calls() != 0 {
		t.Fatal("next_turn must not wake the worker")
	}
	m, _ := alice.Send(context.Background(), inbox.Outgoing{To: "bob", Body: "do it"})
	waitFor(t, func() bool {
		got, _ := store.Get(context.Background(), m.ID)
		return got.Status == inbox.Done
	})
	req := rc.request(0)
	digests := 0
	for _, msg := range req.Messages {
		if strings.Contains(msg.Content, "<inbox>") {
			digests++
		}
	}
	if digests != 1 {
		t.Fatalf("digest injected %d times", digests)
	}
	if !strings.Contains(req.Messages[len(req.Messages)-1].Content, "nextturn only") {
		t.Fatal("next_turn messages should ride along once a turn runs")
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if w.String() != "inbox-worker(bob)" {
		t.Fatalf("String = %q", w.String())
	}
}

func TestWorker_BacksOffWithoutProgress(t *testing.T) {
	store := inbox.NewMemoryStore()
	alice, bob := newBoxes(store)
	p := &inbox.Provider{Box: bob}
	rc := &scriptClient{fn: func(int, llm.Request) (*llm.Response, error) { return nil, errors.New("model down") }}
	r := &agent.Runner{Client: rc}
	w := &inbox.Worker{Provider: p, Agent: r, Request: llm.Request{Model: "m"}, Poll: 20 * time.Millisecond, MaxBackoff: time.Hour}

	_, _ = alice.Send(context.Background(), inbox.Outgoing{To: "bob", Body: "x"})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_ = w.Start(ctx)
	// 20+40+80+160ms 退避:300ms 内最多 5 次;不退避则会有十几次
	if n := rc.calls(); n < 2 || n > 5 {
		t.Fatalf("model calls = %d", n)
	}
}
