package compaction

import (
	"errors"
	"fmt"

	"github.com/rushteam/beauty/contrib/llm"
)

// ErrCompactionStalled 表示压缩连续多次改动了上下文却没有让它变小,判定为压缩回路。
var ErrCompactionStalled = errors.New("compaction: stalled, context is not shrinking")

// StallGuard 观察每次压缩前后的上下文:压缩真的改了内容却没有减少 token 估算,记一次停滞;
// 连续 Limit 次停滞即返回 ErrCompactionStalled。未改动内容(压缩条件未满足)不计数,
// 中间一次真正变小则清零。StallGuard 有状态,应为每个 run 单独创建。
type StallGuard struct {
	// Limit 是允许的连续停滞次数,默认 3。
	Limit int
	// Estimate 是 token 估算函数,nil 用 DefaultEstimate。
	Estimate func(string) int

	stalls int
}

// Observe 记录一次压缩的结果。before 是压缩前的消息,after 是压缩后的消息。
func (g *StallGuard) Observe(before, after []llm.Message) error {
	if sameMessages(before, after) {
		return nil
	}
	if TotalTokens(after, g.Estimate) < TotalTokens(before, g.Estimate) {
		g.stalls = 0
		return nil
	}
	g.stalls++
	limit := g.Limit
	if limit <= 0 {
		limit = 3
	}
	if g.stalls >= limit {
		return fmt.Errorf("%w (%d consecutive compactions without shrinking)", ErrCompactionStalled, g.stalls)
	}
	return nil
}

func sameMessages(a, b []llm.Message) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Role != b[i].Role || a[i].Content != b[i].Content || len(a[i].ToolCalls) != len(b[i].ToolCalls) {
			return false
		}
	}
	return true
}
