// Package rlm 实现 Recursive Language Model 风格的代码执行 agent。
//
// 长文本不直接塞进 prompt,而是作为 REPL 变量 context 交给模型。模型写 JavaScript 代码
// 去切片、检索、打印必要片段;需要理解某个片段时用 llm_query 发起子模型调用;最后用
// FINAL(answer) 结束。这样上下文窗口只承载"代码 + 输出",而不是整篇原文。
//
// 沙箱基于 goja(纯 Go 的 JS 引擎),只暴露 context / print / llm_query / FINAL。
// 每次 Run 使用独立的 goja 运行时。
//
// 与 llm/agent 的关系:Agent.Tool 把它包装成 agent.Tool,可直接挂到上层 agent 上。
// 若希望子调用计入层级预算,把 Client 包一层 llm.WithBudgetPool 即可。
package rlm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rushteam/beauty/contrib/llm"
)

const (
	defaultMaxIterations  = 8
	defaultMaxSubCalls    = 32
	defaultExecTimeout    = 10 * time.Second
	defaultMaxOutputChars = 4000
	previewChars          = 200
)

// ErrMaxIterations 表示根循环在 MaxIterations 轮内没有调用 FINAL。
var ErrMaxIterations = errors.New("rlm: reached max iterations without FINAL")

// Agent 是 RLM 代理。零值字段使用默认值;并发安全(每次 Run 独立沙箱)。
type Agent struct {
	Client llm.Client

	// Model 是根模型;SubModel 用于 llm_query 子调用,为空则与 Model 相同。
	Model    string
	SubModel string

	// MaxIterations 是根循环最多执行几轮(每轮可含多个代码块)。默认 8。
	MaxIterations int
	// MaxSubCalls 是单次 Run 内 llm_query 的总次数上限。默认 32。
	MaxSubCalls int
	// ExecTimeout 是单个代码块的 JS 执行上限。默认 10s。
	// 它只中断 JS;llm_query 阻塞期间的等待由 Run 的 ctx 控制。
	ExecTimeout time.Duration
	// MaxOutputChars 是回灌给模型的单轮输出最大字符数。默认 4000。
	MaxOutputChars int
	// Instructions 追加到系统提示词末尾(可选)。
	Instructions string
}

// Result 是一次 Run 的结果。
type Result struct {
	Answer     string
	Iterations int
	SubCalls   int
	// Transcript 是根循环的完整对话(含代码与执行输出),便于审计与调试。
	Transcript []llm.Message
}

// Run 对 input 回答 question。input 以变量 context 的形式交给模型,不进入 prompt 正文。
// 返回值:成功时 err 为 nil;轮数耗尽返回 ErrMaxIterations(Result 仍有 Transcript)。
func (a *Agent) Run(ctx context.Context, question, input string) (*Result, error) {
	if a.Client == nil {
		return nil, errors.New("rlm: Client is nil")
	}
	sess, err := newSession(a, input)
	if err != nil {
		return nil, err
	}

	msgs := []llm.Message{{Role: llm.User, Content: a.userPrompt(question, input)}}
	res := &Result{}
	defer func() { res.SubCalls = sess.subCalls }()

	for i := 1; i <= a.maxIterations(); i++ {
		resp, err := a.Client.Generate(ctx, llm.Request{
			Model:    a.Model,
			System:   a.systemPrompt(),
			Messages: msgs,
		})
		if err != nil {
			return nil, fmt.Errorf("rlm: root generate: %w", err)
		}
		msgs = append(msgs, llm.Message{Role: llm.Assistant, Content: resp.Content})
		res.Iterations = i

		blocks := extractCode(resp.Content)
		if len(blocks) == 0 {
			msgs = append(msgs, llm.Message{Role: llm.User, Content: noCodeHint})
			continue
		}

		var out strings.Builder
		for _, code := range blocks {
			out.WriteString(sess.exec(ctx, code))
			if sess.final != nil {
				break
			}
		}
		if sess.final != nil {
			res.Answer = *sess.final
			res.Transcript = msgs
			return res, nil
		}

		feedback := truncateRunes(out.String(), a.maxOutputChars())
		if strings.TrimSpace(feedback) == "" {
			feedback = "(no output)"
		}
		msgs = append(msgs, llm.Message{Role: llm.User, Content: "Output:\n" + feedback})
	}
	res.Transcript = msgs
	return res, ErrMaxIterations
}

func (a *Agent) maxIterations() int {
	if a.MaxIterations > 0 {
		return a.MaxIterations
	}
	return defaultMaxIterations
}

func (a *Agent) maxSubCalls() int {
	if a.MaxSubCalls > 0 {
		return a.MaxSubCalls
	}
	return defaultMaxSubCalls
}

func (a *Agent) execTimeout() time.Duration {
	if a.ExecTimeout > 0 {
		return a.ExecTimeout
	}
	return defaultExecTimeout
}

func (a *Agent) maxOutputChars() int {
	if a.MaxOutputChars > 0 {
		return a.MaxOutputChars
	}
	return defaultMaxOutputChars
}

func (a *Agent) subModel() string {
	if a.SubModel != "" {
		return a.SubModel
	}
	return a.Model
}

const noCodeHint = "你的回复中没有可执行的 ```repl 代码块,也没有调用 FINAL。请继续写代码,或调用 FINAL(...) 给出答案。"

func (a *Agent) systemPrompt() string {
	var b strings.Builder
	b.WriteString(`你是一个在 JavaScript REPL 中工作的推理代理。待处理的长文本不在你的上下文里,而是保存在变量 context 中(字符串)。

可用函数:
- print(...args):输出内容。你会在下一轮看到输出(可能被截断),所以只打印必要的片段。
- llm_query(prompt):把 prompt 交给子模型,返回它的文本回答。适合对 context 的某个片段做阅读、抽取、总结。
- FINAL(answer):给出最终答案并结束。answer 可以是字符串,也可以是 JSON 可序列化的值。

规则:
1. 每轮用 ` + "```repl" + ` 代码块回复代码,可以有多个代码块;不要在代码块之外直接给最终答案。
2. 先探查 context(长度、结构、关键词位置),再分块处理;不要一次性打印整个 context。
3. 需要理解语义时用 llm_query 处理片段,再把结果汇总。
4. 得到答案后调用 FINAL(...)。
5. 代码报错时,根据 Error 信息修正后重试。`)
	if a.Instructions != "" {
		b.WriteString("\n\n")
		b.WriteString(a.Instructions)
	}
	return b.String()
}

func (a *Agent) userPrompt(question, input string) string {
	return fmt.Sprintf("问题:%s\n\ncontext 长度:%d 个字符。开头预览:\n\"\"\"\n%s\n\"\"\"\n\n请开始。",
		question, len([]rune(input)), truncateRunes(input, previewChars))
}

// truncateRunes 按 rune 截断到 n 个字符,超出时附加说明。
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + fmt.Sprintf("\n…[truncated %d chars]", len(r)-n)
}
