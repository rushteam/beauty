package questlog

import (
	"errors"
	"iter"
	"math"
	"slices"
)

// ErrRoundOverflow 表示推进后轮次超出 int64 范围。
var ErrRoundOverflow = errors.New("questlog: round overflow")

// CycleCursor 保存已完成的轮数和本轮进度。零值从第 1 轮开始。
type CycleCursor struct {
	Completed int64
	Value     int64 // [0, 最后一档阈值)
}

// CycleCrossing 标识一次跨档，轮次和档位均从 1 开始。
type CycleCrossing struct {
	Round int64
	Crossing
}

// EvaluateCycle 对每轮重复使用同一组阈值，达末档即完成一轮，余量自动结转。
// 按轮次、档位顺序惰性返回结果，大增量无需为所有轮次分配空间。迭代器可重复遍历。
// 只需新进度时可忽略迭代器。若须显式开启下一轮，改用单轮 Evaluate。
// 输入非法或轮次溢出时返回原进度、nil 和错误。
func EvaluateCycle(thresholds []int64, prev CycleCursor, delta int64) (CycleCursor, iter.Seq[CycleCrossing], error) {
	limit, err := thresholdLimit(thresholds)
	if err != nil {
		return prev, nil, err
	}
	if prev.Completed < 0 || prev.Value < 0 || prev.Value >= limit || (prev.Completed == math.MaxInt64 && prev.Value != 0) {
		return prev, nil, ErrProgress
	}
	if delta < 0 {
		return prev, nil, ErrDelta
	}
	// 拆分整轮与余量，避免 prev.Value + delta 溢出。
	rounds, remainder := delta/limit, delta%limit
	if left := limit - prev.Value; remainder >= left {
		rounds++
		remainder -= left
	} else {
		remainder += prev.Value
	}
	if rounds > math.MaxInt64-prev.Completed {
		return prev, nil, ErrRoundOverflow
	}
	next := CycleCursor{Completed: prev.Completed + rounds, Value: remainder}
	if next.Completed == math.MaxInt64 && next.Value != 0 {
		return prev, nil, ErrRoundOverflow
	}
	// 返回后调用方可以复用原切片，迭代结果仍对应本次试算。
	targets := slices.Clone(thresholds)
	return next, func(yield func(CycleCrossing) bool) {
		from := prev.Value
		for done := prev.Completed; ; done++ {
			to := limit
			if done == next.Completed {
				to = next.Value
			}
			for i, target := range targets {
				if target > to {
					break
				}
				if target > from && !yield(CycleCrossing{Round: done + 1, Crossing: Crossing{Stage: i + 1, Threshold: target}}) {
					return
				}
			}
			if done == next.Completed {
				return
			}
			from = 0
		}
	}, nil
}
