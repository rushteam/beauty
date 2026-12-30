package questlog

import (
	"errors"
	"fmt"
)

// ErrSnapshot 表示快照不完整、状态矛盾或与当前定义不兼容。
var ErrSnapshot = errors.New("questlog: invalid snapshot")

// Snapshot 包含所有 owner 的进度和领取状态，不包含任务定义、Meta 和回调。
// 使用 JSON 持久化时 ID 须支持 JSON 往返且保持相等。调用方负责匹配规则版本。
type Snapshot[ID comparable] struct {
	Owners map[string][]State[ID]
}

// Snapshot 返回一致的全量快照。返回的 map 和切片与 Log 相互独立。
func (l *Log[ID]) Snapshot() Snapshot[ID] {
	l.mu.Lock()
	defer l.mu.Unlock()
	owners := make(map[string][]State[ID], len(l.owners))
	for owner, op := range l.owners {
		owners[owner] = l.listLocked(op)
	}
	return Snapshot[ID]{Owners: owners}
}

// Restore 校验后原子替换全部 owner，不触发领取回调。失败保留原状态。
// 空 map 表示清空全部 owner，nil map 视为快照缺失。
func (l *Log[ID]) Restore(snapshot Snapshot[ID]) error {
	if snapshot.Owners == nil {
		return ErrSnapshot
	}
	owners := make(map[string]*ownerProg[ID], len(snapshot.Owners))
	for owner, states := range snapshot.Owners {
		op, err := l.decodeOwner(states)
		if err != nil {
			return err
		}
		owners[owner] = op
	}
	l.mu.Lock()
	l.owners = owners
	l.mu.Unlock()
	return nil
}

// RestoreOwner 从 List 的完整结果恢复一个 owner，不影响其他 owner，不触发回调。
func (l *Log[ID]) RestoreOwner(owner string, states []State[ID]) error {
	op, err := l.decodeOwner(states)
	if err != nil {
		return err
	}
	l.mu.Lock()
	l.owners[owner] = op
	l.mu.Unlock()
	return nil
}

// 任务定义在 New 后只读。先构造私有状态，再统一校验依赖，允许输入顺序不同。
func (l *Log[ID]) decodeOwner(states []State[ID]) (*ownerProg[ID], error) {
	if len(states) != len(l.quests) {
		return nil, fmt.Errorf("%w: expected %d states, got %d", ErrSnapshot, len(l.quests), len(states))
	}
	op := &ownerProg[ID]{progress: make(map[ID]int64, len(states)), claimed: make(map[ID]bool)}
	for i, st := range states {
		q, ok := l.quests[st.ID]
		_, duplicate := op.progress[st.ID]
		if !ok || duplicate || q.Target != st.Target || st.Progress < 0 || st.Progress > q.Target {
			return nil, fmt.Errorf("%w: invalid entry at index %d", ErrSnapshot, i)
		}
		op.progress[st.ID] = st.Progress
		if st.Status == StatusClaimed {
			if st.Progress != q.Target {
				return nil, fmt.Errorf("%w: incomplete claim at index %d", ErrSnapshot, i)
			}
			op.claimed[st.ID] = true
		}
	}
	// 单独 Reset 前置任务后，下游可能已领，或重新锁定但仍保留进度。
	for i, st := range states {
		if l.statusLocked(op, l.quests[st.ID]) != st.Status {
			return nil, fmt.Errorf("%w: inconsistent status at index %d", ErrSnapshot, i)
		}
	}
	return op, nil
}
