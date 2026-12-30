package questlog

import "errors"

var (
	// ErrThresholds 表示阈值为空、非正或未严格递增。
	ErrThresholds = errors.New("questlog: thresholds must be positive and strictly increasing")
	// ErrProgress 表示已有进度不在 [0, 最后一档阈值] 内。
	ErrProgress = errors.New("questlog: progress outside the current rule")
	// ErrDelta 表示增量为负。
	ErrDelta = errors.New("questlog: negative delta")
)

// Cursor 保存单轮累计进度。零值表示尚未推进。调用方负责绑定本轮规则版本。
type Cursor struct {
	Value int64
}

// Crossing 表示本次推进跨过的一档。
type Crossing struct {
	Stage     int   // 从 1 开始的档位序号
	Threshold int64 // 该档的累计进度阈值
}

// Evaluate 按非负增量推进进度，封顶于最后一档，返回新进度及本次跨过的全部档位。
// thresholds 必须非空、为正且严格递增，同一轮中保持不变。结果按档位升序排列，
// 满足 prev.Value < Threshold <= next.Value。输入无效时返回原进度、nil 和错误。
//
// 函数不修改输入，不访问 Log。调用方负责事件去重及原子保存进度和达标记录。
// 时间复杂度 O(n)，额外空间 O(k)，k 为本次跨过的档位数。
func Evaluate(thresholds []int64, prev Cursor, delta int64) (Cursor, []Crossing, error) {
	limit, err := thresholdLimit(thresholds)
	if err != nil {
		return prev, nil, err
	}
	if prev.Value < 0 || prev.Value > limit {
		return prev, nil, ErrProgress
	}
	if delta < 0 {
		return prev, nil, ErrDelta
	}

	// 先限制增量，避免相加时溢出。
	next := Cursor{Value: prev.Value + min(delta, limit-prev.Value)}
	if next == prev {
		return prev, nil, nil
	}
	var crossed []Crossing
	for i, target := range thresholds {
		if target > next.Value {
			break
		}
		if target > prev.Value {
			crossed = append(crossed, Crossing{Stage: i + 1, Threshold: target})
		}
	}
	return next, crossed, nil
}

func thresholdLimit(thresholds []int64) (int64, error) {
	if len(thresholds) == 0 {
		return 0, ErrThresholds
	}
	var limit int64
	for _, target := range thresholds {
		if target <= limit {
			return 0, ErrThresholds
		}
		limit = target
	}
	return limit, nil
}
