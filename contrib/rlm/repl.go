package rlm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/dop251/goja"
	"github.com/rushteam/beauty/contrib/llm"
)

// errSubCallLimit 在 llm_query 次数超过 MaxSubCalls 时抛给 JS。
var errSubCallLimit = errors.New("llm_query: sub-call budget exhausted")

// errExecTimeout 是 ExecTimeout 到期时中断 JS 的原因。
var errExecTimeout = errors.New("execution timed out")

// finalSignal 是 FINAL() 用来中断后续 JS 执行的中断原因。
type finalSignal struct{}

// session 是一次 Run 独占的 goja 沙箱。goja 运行时非并发安全,session 只在 Run 的
// 单个 goroutine 中使用;llm_query 的阻塞调用也发生在这个 goroutine 里。
//
// 沙箱只暴露 context / print / llm_query / FINAL 四个全局量。goja 默认没有 require、
// 文件、网络或 Go 对象访问能力,因此模型代码只能在这四个函数之内行动。
type session struct {
	agent *Agent
	vm    *goja.Runtime
	ctx   context.Context // 当前 Run 的 ctx,供 llm_query 发起子调用

	out      strings.Builder // 当前代码块的 print 输出
	outLimit int             // out 的字节上限,超出部分丢弃(防止 print 爆内存)

	subCalls int
	final    *string
}

func newSession(a *Agent, input string) (*session, error) {
	s := &session{agent: a, vm: goja.New(), outLimit: a.maxOutputChars() * 8}
	if err := s.vm.Set("context", input); err != nil {
		return nil, fmt.Errorf("rlm: set context: %w", err)
	}
	if err := s.vm.Set("print", s.printFn); err != nil {
		return nil, fmt.Errorf("rlm: set print: %w", err)
	}
	if err := s.vm.Set("llm_query", s.llmQueryFn); err != nil {
		return nil, fmt.Errorf("rlm: set llm_query: %w", err)
	}
	if err := s.vm.Set("FINAL", s.finalFn); err != nil {
		return nil, fmt.Errorf("rlm: set FINAL: %w", err)
	}
	return s, nil
}

func (s *session) printFn(call goja.FunctionCall) goja.Value {
	parts := make([]string, 0, len(call.Arguments))
	for _, arg := range call.Arguments {
		parts = append(parts, arg.String())
	}
	if s.out.Len() < s.outLimit {
		s.out.WriteString(strings.Join(parts, " "))
		s.out.WriteByte('\n')
	}
	return goja.Undefined()
}

func (s *session) llmQueryFn(call goja.FunctionCall) goja.Value {
	vm := s.vm
	if s.subCalls >= s.agent.maxSubCalls() {
		panic(vm.NewGoError(errSubCallLimit))
	}
	s.subCalls++
	prompt := call.Argument(0).String()
	resp, err := s.agent.Client.Generate(s.ctx, llm.Request{
		Model:    s.agent.subModel(),
		Messages: []llm.Message{{Role: llm.User, Content: prompt}},
	})
	if err != nil {
		panic(vm.NewGoError(fmt.Errorf("llm_query: %w", err)))
	}
	return vm.ToValue(resp.Content)
}

func (s *session) finalFn(call goja.FunctionCall) goja.Value {
	v := call.Argument(0)
	var ans string
	switch {
	case goja.IsUndefined(v) || goja.IsNull(v):
		ans = ""
	default:
		if str, ok := v.Export().(string); ok {
			ans = str
		} else if b, err := json.Marshal(v.Export()); err == nil {
			ans = string(b)
		} else {
			ans = v.String()
		}
	}
	s.final = &ans
	// 中断后续代码:FINAL 之后的语句不应再执行。
	s.vm.Interrupt(finalSignal{})
	return goja.Undefined()
}

// exec 执行一个代码块,返回要回灌给模型的文本(print 输出 + 可能的错误信息)。
func (s *session) exec(ctx context.Context, code string) string {
	s.ctx = ctx
	s.out.Reset()

	ectx, cancel := context.WithTimeout(ctx, s.agent.execTimeout())
	defer cancel()

	// 与 jsvm 的 interruptOn 相同的模式:AfterFunc 回调一定会在 stop 之前或之后完整结束,
	// 之后再统一 ClearInterrupt,保证中断标志不会泄漏到下一个代码块。
	done := make(chan struct{})
	stop := context.AfterFunc(ectx, func() {
		s.vm.Interrupt(errExecTimeout)
		close(done)
	})
	_, err := s.vm.RunString(code)
	if !stop() {
		<-done
	}
	s.vm.ClearInterrupt()

	var b strings.Builder
	b.WriteString(s.out.String())
	if s.final != nil {
		return b.String()
	}
	if err != nil {
		var ie *goja.InterruptedError
		switch {
		case errors.As(err, &ie) && ie.Value() == errExecTimeout:
			fmt.Fprintf(&b, "Error: execution exceeded %s\n", s.agent.execTimeout())
		case errors.As(err, &ie):
			fmt.Fprintf(&b, "Error: interrupted: %v\n", ie.Value())
		default:
			fmt.Fprintf(&b, "Error: %v\n", err)
		}
	}
	return b.String()
}

// extractCode 取出回复中的 ```repl / ```js / ```javascript 代码块,按出现顺序返回。
// 未闭合的最后一个代码块也会被收下(模型常因 token 上限被截断)。
func extractCode(s string) []string {
	var blocks []string
	var cur strings.Builder
	in, accept := false, false
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimSpace(line)
		if !in {
			if strings.HasPrefix(t, "```") {
				lang := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(t, "```")))
				in = true
				accept = lang == "repl" || lang == "js" || lang == "javascript"
				cur.Reset()
			}
			continue
		}
		if t == "```" {
			if accept {
				blocks = append(blocks, cur.String())
			}
			in = false
			continue
		}
		if accept {
			cur.WriteString(line)
			cur.WriteByte('\n')
		}
	}
	if in && accept && cur.Len() > 0 {
		blocks = append(blocks, cur.String())
	}
	return blocks
}
