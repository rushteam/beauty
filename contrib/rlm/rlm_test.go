package rlm

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rushteam/beauty/contrib/llm"
)

// scripted 按顺序返回根模型回复;子调用(带 subTag 的 prompt)另有固定回答。
type scripted struct {
	mu       sync.Mutex
	roots    []string // 根循环的依次回复
	subReply string
	subErr   error
	rootReqs []llm.Request
	subCalls int
}

func (s *scripted) Generate(_ context.Context, req llm.Request) (*llm.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if req.System != "" { // 根循环带 system prompt,子调用没有
		s.rootReqs = append(s.rootReqs, req)
		if len(s.roots) == 0 {
			return nil, errors.New("script exhausted")
		}
		r := s.roots[0]
		s.roots = s.roots[1:]
		return &llm.Response{Content: r}, nil
	}
	s.subCalls++
	if s.subErr != nil {
		return nil, s.subErr
	}
	return &llm.Response{Content: s.subReply}, nil
}

func (s *scripted) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Chunk, error] {
	return func(yield func(llm.Chunk, error) bool) {
		resp, err := s.Generate(ctx, req)
		if err != nil {
			yield(llm.Chunk{}, err)
			return
		}
		yield(llm.Chunk{Delta: resp.Content}, nil)
	}
}

func TestExtractCode(t *testing.T) {
	in := "先想想。\n```repl\nprint(1)\n```\n再来:\n```python\nprint(2)\n```\n```js\nprint(3)\n```\n```javascript\nFINAL('x')\n"
	got := extractCode(in)
	if len(got) != 3 {
		t.Fatalf("blocks = %d (%q), want 3 (python skipped, unclosed javascript kept)", len(got), got)
	}
	if !strings.Contains(got[0], "print(1)") || !strings.Contains(got[1], "print(3)") || !strings.Contains(got[2], "FINAL('x')") {
		t.Fatalf("unexpected blocks: %q", got)
	}
}

func TestRun_PrintThenFinal(t *testing.T) {
	ctx := "alpha beta gamma"
	c := &scripted{roots: []string{
		"```repl\nprint(context.length)\n```",
		"```repl\nFINAL(context.split(' ')[1])\n```",
	}}
	a := &Agent{Client: c, Model: "root"}
	res, err := a.Run(context.Background(), "第二个词是什么?", ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Answer != "beta" || res.Iterations != 2 {
		t.Fatalf("answer=%q iterations=%d", res.Answer, res.Iterations)
	}
	// 第二轮请求里应包含第一轮 print 的输出(context 长度 16)。
	last := c.rootReqs[1].Messages
	var saw bool
	for _, m := range last {
		if m.Role == llm.User && strings.Contains(m.Content, "Output:\n16") {
			saw = true
		}
	}
	if !saw {
		t.Fatalf("print output was not fed back: %+v", last)
	}
}

func TestRun_ContextNotInPrompt(t *testing.T) {
	secret := "SECRET-BODY-" + strings.Repeat("x", 5000)
	c := &scripted{roots: []string{"```repl\nFINAL('ok')\n```"}}
	a := &Agent{Client: c}
	if _, err := a.Run(context.Background(), "q", secret); err != nil {
		t.Fatal(err)
	}
	first := c.rootReqs[0].Messages[0].Content
	if strings.Contains(first, strings.Repeat("x", 500)) {
		t.Fatal("full context leaked into the prompt")
	}
	if !strings.Contains(first, "context 长度") {
		t.Fatalf("prompt should describe context: %q", first)
	}
}

func TestRun_SubCallsAndLimit(t *testing.T) {
	c := &scripted{
		subReply: "SUB",
		roots: []string{
			"```repl\nlet a = llm_query('one');\nlet b = llm_query('two');\nFINAL(a + b)\n```",
		},
	}
	a := &Agent{Client: c, Model: "root", SubModel: "sub"}
	res, err := a.Run(context.Background(), "q", "ctx")
	if err != nil {
		t.Fatal(err)
	}
	if res.Answer != "SUBSUB" || res.SubCalls != 2 || c.subCalls != 2 {
		t.Fatalf("answer=%q subCalls=%d upstream=%d", res.Answer, res.SubCalls, c.subCalls)
	}
}

func TestRun_SubCallLimitRaisesJSError(t *testing.T) {
	c := &scripted{
		subReply: "S",
		roots: []string{
			"```repl\ntry { for (let i=0;i<5;i++) llm_query('x'); } catch (e) { print('caught: ' + e) }\n```",
			"```repl\nFINAL('done')\n```",
		},
	}
	a := &Agent{Client: c, MaxSubCalls: 2}
	res, err := a.Run(context.Background(), "q", "ctx")
	if err != nil {
		t.Fatal(err)
	}
	if res.Answer != "done" || c.subCalls != 2 {
		t.Fatalf("answer=%q upstream sub calls=%d", res.Answer, c.subCalls)
	}
	feedback := c.rootReqs[1].Messages[len(c.rootReqs[1].Messages)-1].Content
	if !strings.Contains(feedback, "sub-call budget exhausted") {
		t.Fatalf("model should see the limit error, got %q", feedback)
	}
}

func TestRun_SubCallErrorSurfacesToCode(t *testing.T) {
	c := &scripted{
		subErr: errors.New("upstream 503"),
		roots: []string{
			"```repl\ntry { llm_query('x') } catch (e) { print(String(e)) }\n```",
			"```repl\nFINAL('recovered')\n```",
		},
	}
	res, err := (&Agent{Client: c}).Run(context.Background(), "q", "ctx")
	if err != nil {
		t.Fatal(err)
	}
	if res.Answer != "recovered" {
		t.Fatalf("answer=%q", res.Answer)
	}
	fb := c.rootReqs[1].Messages[len(c.rootReqs[1].Messages)-1].Content
	if !strings.Contains(fb, "upstream 503") {
		t.Fatalf("feedback = %q", fb)
	}
}

func TestRun_ExecTimeoutInterruptsAndSessionRecovers(t *testing.T) {
	c := &scripted{roots: []string{
		"```repl\nwhile (true) {}\n```",
		"```repl\nFINAL('after')\n```",
	}}
	a := &Agent{Client: c, ExecTimeout: 100 * time.Millisecond}
	start := time.Now()
	res, err := a.Run(context.Background(), "q", "ctx")
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("infinite loop was not interrupted in time")
	}
	if res.Answer != "after" {
		t.Fatalf("answer=%q, session should be reusable after an interrupt", res.Answer)
	}
	fb := c.rootReqs[1].Messages[len(c.rootReqs[1].Messages)-1].Content
	if !strings.Contains(fb, "execution exceeded") {
		t.Fatalf("feedback = %q", fb)
	}
}

func TestRun_SandboxHasNoRequireOrProcess(t *testing.T) {
	c := &scripted{roots: []string{
		"```repl\nprint(typeof require, typeof process, typeof setTimeout, typeof globalThis.fetch)\n```",
		"```repl\nFINAL('ok')\n```",
	}}
	if _, err := (&Agent{Client: c}).Run(context.Background(), "q", "ctx"); err != nil {
		t.Fatal(err)
	}
	fb := c.rootReqs[1].Messages[len(c.rootReqs[1].Messages)-1].Content
	if !strings.Contains(fb, "undefined undefined undefined undefined") {
		t.Fatalf("host capabilities leaked into sandbox: %q", fb)
	}
}

func TestRun_NoCodeNudgesThenFinal(t *testing.T) {
	c := &scripted{roots: []string{
		"我想想答案是……",
		"```repl\nFINAL(42)\n```",
	}}
	res, err := (&Agent{Client: c}).Run(context.Background(), "q", "ctx")
	if err != nil {
		t.Fatal(err)
	}
	if res.Answer != "42" || res.Iterations != 2 {
		t.Fatalf("answer=%q iterations=%d", res.Answer, res.Iterations)
	}
	nudge := c.rootReqs[1].Messages[len(c.rootReqs[1].Messages)-1].Content
	if nudge != noCodeHint {
		t.Fatalf("expected nudge, got %q", nudge)
	}
}

func TestRun_FinalObjectIsJSON(t *testing.T) {
	c := &scripted{roots: []string{"```repl\nFINAL({n: 3, tags: ['a']})\n```"}}
	res, err := (&Agent{Client: c}).Run(context.Background(), "q", "ctx")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		N    int      `json:"n"`
		Tags []string `json:"tags"`
	}
	if err := json.Unmarshal([]byte(res.Answer), &got); err != nil || got.N != 3 || got.Tags[0] != "a" {
		t.Fatalf("answer=%q err=%v", res.Answer, err)
	}
}

func TestRun_MaxIterations(t *testing.T) {
	c := &scripted{roots: []string{"```repl\nprint(1)\n```", "```repl\nprint(2)\n```"}}
	res, err := (&Agent{Client: c, MaxIterations: 2}).Run(context.Background(), "q", "ctx")
	if !errors.Is(err, ErrMaxIterations) {
		t.Fatalf("err = %v", err)
	}
	if res == nil || res.Iterations != 2 || len(res.Transcript) == 0 {
		t.Fatalf("result = %+v", res)
	}
}

func TestRun_OutputTruncated(t *testing.T) {
	c := &scripted{roots: []string{
		"```repl\nprint('y'.repeat(100))\n```",
		"```repl\nFINAL('ok')\n```",
	}}
	if _, err := (&Agent{Client: c, MaxOutputChars: 10}).Run(context.Background(), "q", "ctx"); err != nil {
		t.Fatal(err)
	}
	fb := c.rootReqs[1].Messages[len(c.rootReqs[1].Messages)-1].Content
	// print 输出 = 100 个 y + 换行 = 101 个字符,保留 10 个,截掉 91 个。
	if !strings.Contains(fb, "[truncated 91 chars]") {
		t.Fatalf("feedback not truncated: %q", fb)
	}
}

func TestRun_RootErrorPropagates(t *testing.T) {
	c := &scripted{} // 无脚本 → 根调用报错
	_, err := (&Agent{Client: c}).Run(context.Background(), "q", "ctx")
	if err == nil || !strings.Contains(err.Error(), "root generate") {
		t.Fatalf("err = %v", err)
	}
}

func TestAgentTool(t *testing.T) {
	c := &scripted{roots: []string{"```repl\nFINAL(context.toUpperCase())\n```"}}
	tool := (&Agent{Client: c}).Tool("reason_long", "用代码推理长文本")
	out, err := tool.Call(context.Background(), json.RawMessage(`{"question":"大写?","input":"abc"}`))
	if err != nil || out != "ABC" {
		t.Fatalf("out=%q err=%v", out, err)
	}
	if tool.Def.Name != "reason_long" {
		t.Fatalf("name = %q", tool.Def.Name)
	}
}
