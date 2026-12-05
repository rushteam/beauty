package eval_test

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"math"
	"strings"
	"testing"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent/eval"
)

func arm(clean, runs int) eval.Arm {
	var a eval.Arm
	for i := range runs {
		if i < clean {
			a.Add(eval.Clean)
		} else {
			a.Add(eval.Failed)
		}
	}
	return a
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestArm(t *testing.T) {
	var a eval.Arm
	a.Add(eval.Clean)
	a.Add(eval.Reworked)
	a.Add(eval.Failed)
	a.Add(eval.Clean)
	if a.Runs != 4 || a.Clean != 2 || a.Reworked != 1 || a.Failed != 1 || a.CleanRate() != 0.5 {
		t.Fatalf("arm = %+v rate=%v", a, a.CleanRate())
	}
	if (eval.Arm{}).CleanRate() != 0 {
		t.Fatal("空组成功率应为 0")
	}
}

func TestProbWorse(t *testing.T) {
	if p := eval.ProbWorse(eval.Arm{}, eval.Arm{}); !near(p, 0.5) {
		t.Fatalf("无数据应为 0.5, got %v", p)
	}
	// 候选 U(0,1),对照 Beta(2,1):P(pB > pA) = ∫ 2b·b db = 2/3。
	if p := eval.ProbWorse(eval.Arm{}, arm(1, 1)); !near(p, 2.0/3) {
		t.Fatalf("want 2/3, got %v", p)
	}
	if p := eval.ProbWorse(arm(5, 10), arm(5, 10)); !near(p, 0.5) {
		t.Fatalf("相同数据应为 0.5, got %v", p)
	}
	for _, c := range [][4]int{{3, 10, 8, 10}, {0, 4, 4, 4}, {40, 50, 30, 60}} {
		a, b := arm(c[0], c[1]), arm(c[2], c[3])
		if s := eval.ProbWorse(a, b) + eval.ProbWorse(b, a); !near(s, 1) {
			t.Fatalf("P(a<b)+P(b<a) 应为 1, got %v for %v", s, c)
		}
	}
	if p := eval.ProbWorse(arm(0, 10), arm(10, 10)); p < 0.999 {
		t.Fatalf("明显更差应接近 1, got %v", p)
	}
	if p := eval.ProbWorse(arm(10, 10), arm(0, 10)); p > 0.001 {
		t.Fatalf("明显更好应接近 0, got %v", p)
	}
}

func TestDecide(t *testing.T) {
	cases := []struct {
		name      string
		cand, ctl eval.Arm
		want      eval.Decision
		early     bool
	}{
		{"样本不足", arm(1, 2), arm(2, 2), eval.DecisionRunning, false},
		{"明显更差提前止损", arm(0, 3), arm(3, 3), eval.DecisionFailed, true},
		{"达到样本后更差", arm(2, 5), arm(4, 5), eval.DecisionFailed, false},
		{"不差于对照", arm(5, 6), arm(4, 6), eval.DecisionPassed, false},
	}
	for _, c := range cases {
		v := eval.Decide(c.cand, c.ctl, eval.CanaryConfig{})
		if v.Decision != c.want || v.EarlyStop != c.early {
			t.Errorf("%s: got %+v", c.name, v)
		}
	}
	if v := eval.Decide(arm(0, 3), arm(3, 3), eval.CanaryConfig{EarlyStopProb: 0.999}); v.Decision != eval.DecisionRunning {
		t.Fatalf("阈值可配置: %+v", v)
	}
}

func TestBucket(t *testing.T) {
	if eval.Bucket("u1", "exp") != eval.Bucket("u1", "exp") {
		t.Fatal("分桶应稳定")
	}
	in, differ := 0, 0
	for i := range 2000 {
		u := fmt.Sprintf("user-%d", i)
		b := eval.Bucket(u, "exp-a")
		if b < 0 || b >= 100 {
			t.Fatalf("bucket %d out of range", b)
		}
		if eval.InCanary(u, "exp-a", 30) {
			in++
		}
		if b != eval.Bucket(u, "exp-b") {
			differ++
		}
	}
	if in < 500 || in > 700 {
		t.Fatalf("30%% 灰度应约 600 人, got %d", in)
	}
	if differ < 1500 {
		t.Fatalf("不同实验的分桶应相互独立, differ=%d", differ)
	}
}

func TestCompare(t *testing.T) {
	ctx := context.Background()
	positionBiased := func(context.Context, string, string) (eval.Choice, error) { return eval.ChoiceA, nil }
	cmp, err := eval.Compare(ctx, positionBiased, "old", "new")
	if err != nil || cmp.Winner != eval.WinnerInconsistent || cmp.Consistent {
		t.Fatalf("只偏好 A 位的裁判应判为不一致: %+v %v", cmp, err)
	}

	prefersGood := func(_ context.Context, a, b string) (eval.Choice, error) {
		switch {
		case strings.Contains(a, "good") == strings.Contains(b, "good"):
			return eval.ChoiceTie, nil
		case strings.Contains(a, "good"):
			return eval.ChoiceA, nil
		default:
			return eval.ChoiceB, nil
		}
	}
	if cmp, _ := eval.Compare(ctx, prefersGood, "bad", "good"); cmp.Winner != eval.WinnerCandidate || !cmp.Consistent {
		t.Fatalf("want candidate, got %+v", cmp)
	}
	if cmp, _ := eval.Compare(ctx, prefersGood, "good", "bad"); cmp.Winner != eval.WinnerBaseline {
		t.Fatalf("want baseline, got %+v", cmp)
	}
	if cmp, _ := eval.Compare(ctx, prefersGood, "x", "y"); cmp.Winner != eval.WinnerTie {
		t.Fatalf("want tie, got %+v", cmp)
	}

	bad := func(context.Context, string, string) (eval.Choice, error) { return "C", nil }
	if _, err := eval.Compare(ctx, bad, "a", "b"); err == nil {
		t.Fatal("非法选择应报错")
	}
	failing := func(context.Context, string, string) (eval.Choice, error) { return "", errors.New("down") }
	if _, err := eval.Compare(ctx, failing, "a", "b"); err == nil {
		t.Fatal("裁判出错应返回错误")
	}
}

type scriptedClient struct {
	replies []string
	prompts []string
}

func (c *scriptedClient) Generate(_ context.Context, req llm.Request) (*llm.Response, error) {
	c.prompts = append(c.prompts, req.Messages[0].Content)
	r := c.replies[0]
	c.replies = c.replies[1:]
	return &llm.Response{Content: r}, nil
}

func (c *scriptedClient) Stream(context.Context, llm.Request) iter.Seq2[llm.Chunk, error] {
	return func(func(llm.Chunk, error) bool) {}
}

func TestLLMJudge(t *testing.T) {
	c := &scriptedClient{replies: []string{"```json\n{\"winner\": \"B\"}\n```", `{'winner': 'a',}`}}
	judge := eval.LLMJudge(c, "m", "结论准确", "无冗余")
	cmp, err := eval.Compare(context.Background(), judge, "OLD-OUT", "NEW-OUT")
	if err != nil {
		t.Fatal(err)
	}
	if cmp.Winner != eval.WinnerCandidate {
		t.Fatalf("两轮都选 NEW 应判 candidate, got %+v", cmp)
	}
	if !strings.Contains(c.prompts[0], "1. 结论准确") || strings.Index(c.prompts[0], "OLD-OUT") > strings.Index(c.prompts[0], "NEW-OUT") {
		t.Fatalf("第一轮 baseline 应在 A 位: %s", c.prompts[0])
	}
	if strings.Index(c.prompts[1], "NEW-OUT") > strings.Index(c.prompts[1], "OLD-OUT") {
		t.Fatalf("第二轮应交换位置: %s", c.prompts[1])
	}

	c = &scriptedClient{replies: []string{"我觉得 A 更好"}}
	if _, err := eval.LLMJudge(c, "m")(context.Background(), "a", "b"); err == nil {
		t.Fatal("非 JSON 回复应报错")
	}
}
