package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
)

// Choice 是裁判对一轮 A/B 对比的选择。
type Choice string

const (
	ChoiceA   Choice = "A"
	ChoiceB   Choice = "B"
	ChoiceTie Choice = "tie"
)

// Judge 比较同一任务的两份输出,返回更好的一方。Compare 会以交换后的顺序再调用一次。
type Judge func(ctx context.Context, a, b string) (Choice, error)

// Winner 是 Compare 的结论。
type Winner string

const (
	WinnerBaseline     Winner = "baseline"
	WinnerCandidate    Winner = "candidate"
	WinnerTie          Winner = "tie"
	WinnerInconsistent Winner = "inconsistent" // 两轮结论不一致,应忽略
)

// Comparison 是一次换位双评的结果。
type Comparison struct {
	Winner     Winner
	Consistent bool
	Round1     Winner // baseline 为 A、candidate 为 B
	Round2     Winner // candidate 为 A、baseline 为 B
}

// Compare 让 judge 评两轮:第一轮 baseline 在 A 位,第二轮交换位置。
// 只有两轮结论一致才采信,否则返回 WinnerInconsistent——LLM 裁判普遍偏好某一位置,
// 换位后结论翻转说明差异不足以压过这种偏差。
func Compare(ctx context.Context, judge Judge, baseline, candidate string) (Comparison, error) {
	c1, err := judge(ctx, baseline, candidate)
	if err != nil {
		return Comparison{}, fmt.Errorf("eval: judge round 1: %w", err)
	}
	c2, err := judge(ctx, candidate, baseline)
	if err != nil {
		return Comparison{}, fmt.Errorf("eval: judge round 2: %w", err)
	}
	r1, err := mapChoice(c1, false)
	if err != nil {
		return Comparison{}, err
	}
	r2, err := mapChoice(c2, true)
	if err != nil {
		return Comparison{}, err
	}
	cmp := Comparison{Round1: r1, Round2: r2, Winner: WinnerInconsistent}
	if r1 == r2 {
		cmp.Winner, cmp.Consistent = r1, true
	}
	return cmp, nil
}

func mapChoice(c Choice, swapped bool) (Winner, error) {
	switch c {
	case ChoiceTie:
		return WinnerTie, nil
	case ChoiceA:
		if swapped {
			return WinnerCandidate, nil
		}
		return WinnerBaseline, nil
	case ChoiceB:
		if swapped {
			return WinnerBaseline, nil
		}
		return WinnerCandidate, nil
	}
	return "", fmt.Errorf("eval: invalid judge choice %q", c)
}

// LLMJudge 返回一个用 client 做两两对比的 Judge。checklist 是逐条"是/否"评判标准,
// 让模型只做相对比较而不打绝对分,方差更低;为空时只要求整体比较。
// 模型须返回 {"winner":"A|B|tie"},允许被代码围栏包裹或带少量格式错误。
func LLMJudge(client llm.Client, model string, checklist ...string) Judge {
	return func(ctx context.Context, a, b string) (Choice, error) {
		var sb strings.Builder
		sb.WriteString("请对比同一任务的两份输出,只看业务质量,忽略篇幅长短与措辞偏好。\n")
		if len(checklist) > 0 {
			sb.WriteString("按以下标准逐条判断:\n")
			for i, c := range checklist {
				fmt.Fprintf(&sb, "%d. %s\n", i+1, c)
			}
		}
		sb.WriteString("\n--- 方案 A ---\n")
		sb.WriteString(a)
		sb.WriteString("\n\n--- 方案 B ---\n")
		sb.WriteString(b)
		resp, err := client.Generate(ctx, llm.Request{
			Model:    model,
			System:   `你是输出质量评审。只输出严格 JSON:{"winner":"A|B|tie"}。两份实质等价时返回 "tie"。`,
			Messages: []llm.Message{{Role: llm.User, Content: sb.String()}},
		})
		if err != nil {
			return "", err
		}
		return parseChoice(resp.Content)
	}
}

func parseChoice(raw string) (Choice, error) {
	body, ok := agent.RepairJSON([]byte(raw))
	if !ok {
		return "", fmt.Errorf("eval: judge returned no JSON: %.200q", raw)
	}
	var parsed struct {
		Winner string `json:"winner"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("eval: decode judge response: %w", err)
	}
	switch w := strings.TrimSpace(parsed.Winner); {
	case strings.EqualFold(w, "A"):
		return ChoiceA, nil
	case strings.EqualFold(w, "B"):
		return ChoiceB, nil
	case strings.EqualFold(w, "tie"):
		return ChoiceTie, nil
	default:
		return "", fmt.Errorf("eval: invalid judge winner %q", parsed.Winner)
	}
}
