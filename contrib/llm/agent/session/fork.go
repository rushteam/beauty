package session

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
)

var (
	// ErrForkHistoryUnavailable 表示无法读取可分叉的会话日志。
	ErrForkHistoryUnavailable = errors.New("session: fork requires recorded session history")
	// ErrForkTurnIncomplete 表示找不到指定的已完成顶层轮次，或其历史中的工具调用不完整。
	ErrForkTurnIncomplete = errors.New("session: fork turn is missing or incomplete")
	// ErrForkTargetExists 表示目标 ID 已被会话或其他分叉占用。
	ErrForkTargetExists = errors.New("session: fork target already exists")
)

// ForkAtTurn 从 sourceID 复制历史到指定的已完成顶层 runID（含），创建可立即 Run 的新会话。
// Store 还需实现 EventStore。目标 ID 的分叉和其他写入应由调用方串行化。
func (m *Manager) ForkAtTurn(ctx context.Context, sourceID, newID, runID string) (*Session, error) {
	if sourceID == "" || newID == "" || runID == "" {
		return nil, errors.New("session: fork requires source, target and run IDs")
	}
	if sourceID == newID {
		return nil, fmt.Errorf("%w: %q", ErrForkTargetExists, newID)
	}
	log, ok := m.Store.(EventStore)
	if !ok {
		return nil, ErrForkHistoryUnavailable
	}
	m.forkMu.Lock()
	defer m.forkMu.Unlock()

	target, err := m.Store.Load(ctx, newID)
	if err != nil {
		return nil, fmt.Errorf("session: fork read target %q: %w", newID, err)
	}
	if target != nil {
		return nil, fmt.Errorf("%w: %q", ErrForkTargetExists, newID)
	}
	source, err := m.Store.Load(ctx, sourceID)
	if err != nil {
		return nil, fmt.Errorf("session: fork read source %q: %w", sourceID, err)
	}
	if source == nil {
		return nil, fmt.Errorf("%w: %q", ErrForkHistoryUnavailable, sourceID)
	}
	events, err := log.LoadEvents(ctx, sourceID)
	if err != nil {
		return nil, fmt.Errorf("session: fork read source history %q: %w", sourceID, err)
	}
	if len(events) == 0 {
		return nil, fmt.Errorf("%w: %q", ErrForkHistoryUnavailable, sourceID)
	}
	index := completedTurnIndex(source, events, runID)
	if index < 0 {
		return nil, fmt.Errorf("%w: %q", ErrForkTurnIncomplete, runID)
	}

	prefix := events[:index+1]
	branch := cloneSession(ReplayToSession(newID, prefix))
	if !completeToolHistory(branch.Messages) {
		return nil, fmt.Errorf("%w: unmatched tool calls through %q", ErrForkTurnIncomplete, runID)
	}
	copyForkRuns(branch, source, prefix)
	branch.UpdatedAt = time.Now()

	fork := SessionEvent{Kind: EventSessionForked, Timestamp: branch.UpdatedAt, RunID: runID, ForkFrom: sourceID, ForkAt: index}
	existing, err := log.LoadEvents(ctx, newID)
	if err != nil {
		return nil, fmt.Errorf("session: fork read target history %q: %w", newID, err)
	}
	if len(existing) == 0 {
		if err := log.AppendEvents(ctx, newID, forkEvents(prefix, fork)...); err != nil {
			return nil, fmt.Errorf("session: fork write target history %q: %w", newID, err)
		}
	} else {
		// 上次已写入分叉日志但快照保存失败时，重试只补写快照。
		last := existing[len(existing)-1]
		if len(existing) != len(prefix)+1 || last.Kind != fork.Kind || last.RunID != runID || last.ForkFrom != sourceID || last.ForkAt != index {
			return nil, fmt.Errorf("%w: %q", ErrForkTargetExists, newID)
		}
		branch.UpdatedAt = last.Timestamp
	}
	if err := m.Store.Save(ctx, branch); err != nil {
		return nil, fmt.Errorf("session: fork save target %q: %w", newID, err)
	}
	return branch, nil
}

func completedTurnIndex(source *Session, events []SessionEvent, runID string) int {
	if source.PendingRunID == runID {
		return -1
	}
	legacyDone := false
	for _, run := range source.Runs {
		if run.ID != runID {
			continue
		}
		if run.ParentID != "" || run.Status != agent.StatusDone {
			return -1
		}
		legacyDone = true
		break
	}
	last := -1
	for i, ev := range events {
		if ev.RunID != runID || ev.Kind == EventSessionForked {
			continue
		}
		if ev.Kind == EventTurnCompleted {
			return i
		}
		last = i
	}
	if legacyDone && last >= 0 && events[last].Kind == EventAssistantMessage && events[last].Message != nil {
		return last
	}
	return -1
}

func completeToolHistory(messages []llm.Message) bool {
	pending := make(map[string]struct{})
	for _, msg := range messages {
		if msg.Role == llm.Tool {
			if _, ok := pending[msg.ToolCallID]; !ok {
				return false
			}
			delete(pending, msg.ToolCallID)
			continue
		}
		if len(pending) != 0 {
			return false
		}
		for _, call := range msg.ToolCalls {
			if _, ok := pending[call.ID]; ok || call.ID == "" || msg.Role != llm.Assistant {
				return false
			}
			pending[call.ID] = struct{}{}
		}
	}
	return len(pending) == 0
}

func copyForkRuns(branch, source *Session, prefix []SessionEvent) {
	included := make(map[string]bool)
	for _, ev := range prefix {
		if ev.Kind != EventSessionForked && ev.RunID != "" {
			included[ev.RunID] = true
		}
	}
	for _, run := range source.Runs {
		if run.ParentID == "" && run.Status != agent.StatusDone {
			delete(included, run.ID)
		}
	}
	for _, run := range source.Runs {
		if run.ParentID == "" && included[run.ID] {
			branch.Runs = append(branch.Runs, run)
			branch.Usage = branch.Usage.Add(run.Usage)
		} else if run.ParentID != "" && included[run.ParentID] {
			branch.Runs = append(branch.Runs, run)
		}
	}
}
