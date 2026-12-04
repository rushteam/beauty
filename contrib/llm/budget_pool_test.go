package llm_test

import (
	"context"
	"errors"
	"iter"
	"strings"
	"sync"
	"testing"

	"github.com/rushteam/beauty/contrib/llm"
)

// poolFake 每次调用固定消耗 cost token。
type poolFake struct {
	cost int
	mu   sync.Mutex
	n    int
}

func (f *poolFake) Generate(context.Context, llm.Request) (*llm.Response, error) {
	f.mu.Lock()
	f.n++
	f.mu.Unlock()
	return &llm.Response{Content: "ok", Usage: llm.Usage{InputTokens: f.cost, OutputTokens: 0}}, nil
}

func (f *poolFake) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Chunk, error] {
	return func(yield func(llm.Chunk, error) bool) {
		resp, err := f.Generate(ctx, req)
		if err != nil {
			yield(llm.Chunk{}, err)
			return
		}
		u := resp.Usage
		yield(llm.Chunk{Delta: "ok", Usage: &u}, nil)
	}
}

func TestBudgetPool_ChargesWholeChain(t *testing.T) {
	root := llm.NewBudgetPool("tenant", 0) // 不限额,只统计
	session := root.Child("session", 0)
	run := session.Child("run", 100)

	c := llm.WithBudgetPool(&poolFake{cost: 30}, run)
	if _, err := c.Generate(context.Background(), llm.Request{}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []*llm.BudgetPool{root, session, run} {
		if p.Used() != 30 {
			t.Fatalf("%s used = %d, want 30", p.Name(), p.Used())
		}
	}
	if run.Remaining() != 70 {
		t.Fatalf("remaining = %d, want 70", run.Remaining())
	}
}

func TestBudgetPool_AncestorExhaustionBlocks(t *testing.T) {
	// 子节点本身不限额,但父节点只有 50:父节点耗尽后子节点也必须被拒绝。
	tenant := llm.NewBudgetPool("tenant", 50)
	a := tenant.Child("a", 0)
	b := tenant.Child("b", 0)

	fake := &poolFake{cost: 30}
	ca := llm.WithBudgetPool(fake, a)
	cb := llm.WithBudgetPool(fake, b)

	if _, err := ca.Generate(context.Background(), llm.Request{}); err != nil { // tenant=30
		t.Fatal(err)
	}
	// tenant=60,超限的这次仍返回响应,但错误为 ErrBudgetExceeded(与 Budget 一致)。
	resp, err := cb.Generate(context.Background(), llm.Request{})
	if !errors.Is(err, llm.ErrBudgetExceeded) || resp == nil {
		t.Fatalf("resp=%v err=%v, want response + ErrBudgetExceeded", resp, err)
	}
	_, err = ca.Generate(context.Background(), llm.Request{})
	if !errors.Is(err, llm.ErrBudgetExceeded) {
		t.Fatalf("sibling must be blocked by exhausted ancestor, err = %v", err)
	}
	if fake.n != 2 {
		t.Fatalf("upstream calls = %d, want 2 (third must be refused before the call)", fake.n)
	}
}

func TestBudgetPool_ErrorNamesExhaustedLevel(t *testing.T) {
	tenant := llm.NewBudgetPool("tenant", 10)
	run := tenant.Child("run", 0)
	c := llm.WithBudgetPool(&poolFake{cost: 20}, run)
	_, _ = c.Generate(context.Background(), llm.Request{}) // tenant 超限

	_, err := c.Generate(context.Background(), llm.Request{})
	if !errors.Is(err, llm.ErrBudgetExceeded) {
		t.Fatalf("err = %v", err)
	}
	if got := err.Error(); !strings.Contains(got, "tenant") {
		t.Fatalf("error should name the exhausted level, got %q", got)
	}
}

func TestBudgetPool_StreamUsageCharged(t *testing.T) {
	run := llm.NewBudgetPool("run", 25)
	c := llm.WithBudgetPool(&poolFake{cost: 20}, run)

	var gotErr error
	for _, err := range c.Stream(context.Background(), llm.Request{}) {
		if err != nil {
			gotErr = err
		}
	}
	if run.Used() != 20 || gotErr != nil {
		t.Fatalf("used=%d err=%v", run.Used(), gotErr)
	}

	// 第二次流式调用:20 已用,<25 仍放行,用量 40 后下一次必须被拒。
	for range c.Stream(context.Background(), llm.Request{}) {
	}
	gotErr = nil
	for _, err := range c.Stream(context.Background(), llm.Request{}) {
		if err != nil {
			gotErr = err
		}
	}
	if !errors.Is(gotErr, llm.ErrBudgetExceeded) {
		t.Fatalf("third stream should be refused, err = %v", gotErr)
	}
}

// 预检查在调用之前,在途请求可能同时通过检查,因此并发下允许超出;这里只验证
// 并发计数不丢失(-race 下无竞争)且最终达到上限附近。
func TestBudgetPool_ConcurrentAccounting(t *testing.T) {
	run := llm.NewBudgetPool("run", 100)
	c := llm.WithBudgetPool(&poolFake{cost: 10}, run)

	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = c.Generate(context.Background(), llm.Request{})
		}()
	}
	wg.Wait()
	if run.Used() < 100 {
		t.Fatalf("used = %d, expected to reach the limit", run.Used())
	}
}
