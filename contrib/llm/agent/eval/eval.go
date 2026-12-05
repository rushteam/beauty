// Package eval 提供 agent 改动(提示词、模型、工具、流程)上线前后的效果评测原语。
//
// 解决的问题:改了一版提示词,"感觉更好"不能作为上线依据;全量切换又可能让成功率悄悄下降。
// 需要的是:把真实流量稳定地分到新旧两组、用少量样本判断新版是否"很可能更差"、
// 对输出质量做不受位置偏好影响的两两对比。
//
// 核心机制:
//   - Grade/Arm:把一次运行分为失败 / 返工后成功 / 一次成功,按组累计;
//     GradeOutcome 从 RunOutcome、Tracker/Track 从 Runner 或 workflow 事件流得出 Grade;
//   - Bucket/InCanary:按 (单元 ID, 实验 ID) 稳定哈希分桶,同一单元始终落在同一组,
//     不同实验之间相互独立;
//   - ProbWorse:Beta-Binomial 后验下"候选组一次成功率低于对照组"的概率(精确闭式解),
//     小样本也有意义,不依赖正态近似;
//   - Decide:按可配置阈值给出 Running / Passed / Failed,明显更差时提前止损;
//   - Compare:两两比较时交换 A/B 位置各评一轮,两轮一致才采信,抵消 LLM 裁判的位置偏好。
//
// 本包只提供机制:不存储运行记录、不决定何时发布,阈值全部可配置。
package eval

import (
	"hash/fnv"
	"math"
)

// Grade 是一次运行的结果等级。
type Grade int

const (
	Failed   Grade = iota // 失败或被取消
	Reworked              // 成功,但经历过返工/重试
	Clean                 // 一次成功
)

// Arm 累计一组(对照组或候选组)的运行结果。零值可用。
type Arm struct {
	Runs     int
	Clean    int
	Reworked int
	Failed   int
}

// Add 计入一次运行。
func (a *Arm) Add(g Grade) {
	a.Runs++
	switch g {
	case Clean:
		a.Clean++
	case Reworked:
		a.Reworked++
	default:
		a.Failed++
	}
}

// CleanRate 返回一次成功率;没有运行时为 0。
func (a Arm) CleanRate() float64 {
	if a.Runs == 0 {
		return 0
	}
	return float64(a.Clean) / float64(a.Runs)
}

// Bucket 把 unitID 稳定地映射到 [0,100):同一单元在同一实验里永远落在同一桶,
// 不同 experimentID 的分桶相互独立。unitID 可以是用户、会话或 run。
func Bucket(unitID, experimentID string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(experimentID))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(unitID))
	return int(h.Sum32() % 100)
}

// InCanary 报告 unitID 是否落在该实验 percent% 的候选组里。
func InCanary(unitID, experimentID string, percent int) bool {
	return Bucket(unitID, experimentID) < percent
}

// ProbWorse 返回候选组一次成功率低于对照组的后验概率。两组的一次成功率各自服从
// Beta(1+Clean, 1+Runs-Clean)(均匀先验),用整数参数下的精确闭式解计算:
//
//	P(pB > pA) = Σ_{i=0}^{αB-1} B(αA+i, βA+βB) / ((βB+i)·B(1+i, βB)·B(αA, βA))
//
// 其中 A 为候选组、B 为对照组。两组都没有数据时为 0.5。
func ProbWorse(candidate, control Arm) float64 {
	alphaA, betaA := float64(1+candidate.Clean), float64(1+candidate.Runs-candidate.Clean)
	alphaB, betaB := 1+control.Clean, float64(1+control.Runs-control.Clean)
	total := 0.0
	for i := range alphaB {
		fi := float64(i)
		total += math.Exp(lbeta(alphaA+fi, betaA+betaB) - math.Log(betaB+fi) - lbeta(1+fi, betaB) - lbeta(alphaA, betaA))
	}
	return min(1, max(0, total))
}

func lbeta(a, b float64) float64 {
	la, _ := math.Lgamma(a)
	lb, _ := math.Lgamma(b)
	lab, _ := math.Lgamma(a + b)
	return la + lb - lab
}

// Decision 是灰度实验的判定。
type Decision string

const (
	DecisionRunning Decision = "running" // 样本不足,继续实验
	DecisionPassed  Decision = "passed"  // 候选组不差于对照组
	DecisionFailed  Decision = "failed"  // 候选组很可能更差,应停止
)

// CanaryConfig 是灰度判定阈值。零值字段使用默认值。
type CanaryConfig struct {
	// MinRuns 为每组至少需要的运行数,默认 5。
	MinRuns int
	// EarlyStopRuns 为提前止损所需的每组最少运行数,默认 3。
	EarlyStopRuns int
	// EarlyStopProb 为提前止损的 ProbWorse 阈值,默认 0.95。
	EarlyStopProb float64
	// FailProb 为达到 MinRuns 后判定失败的 ProbWorse 阈值,默认 0.8。
	FailProb float64
}

func (c CanaryConfig) withDefaults() CanaryConfig {
	if c.MinRuns <= 0 {
		c.MinRuns = 5
	}
	if c.EarlyStopRuns <= 0 {
		c.EarlyStopRuns = 3
	}
	if c.EarlyStopProb <= 0 {
		c.EarlyStopProb = 0.95
	}
	if c.FailProb <= 0 {
		c.FailProb = 0.8
	}
	return c
}

// Verdict 是一次灰度判定的结果。
type Verdict struct {
	Decision  Decision
	ProbWorse float64
	EarlyStop bool // 未达到 MinRuns 即因明显更差而止损
}

// Decide 根据两组累计结果给出灰度判定。
func Decide(candidate, control Arm, cfg CanaryConfig) Verdict {
	cfg = cfg.withDefaults()
	p := ProbWorse(candidate, control)
	v := Verdict{Decision: DecisionRunning, ProbWorse: p}
	switch {
	case candidate.Runs >= cfg.EarlyStopRuns && control.Runs >= cfg.EarlyStopRuns && p >= cfg.EarlyStopProb:
		v.Decision = DecisionFailed
		v.EarlyStop = candidate.Runs < cfg.MinRuns || control.Runs < cfg.MinRuns
	case candidate.Runs < cfg.MinRuns || control.Runs < cfg.MinRuns:
	case p >= cfg.FailProb:
		v.Decision = DecisionFailed
	default:
		v.Decision = DecisionPassed
	}
	return v
}
