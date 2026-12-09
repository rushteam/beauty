package workflow

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
)

// ErrNoCheckpoint 表示 run 没有任何检查点。
var ErrNoCheckpoint = errors.New("workflow: no checkpoint")

// CheckpointStore 按 run 追加保存工作流检查点,供崩溃恢复、人工关口续跑与回到任意一步重跑。
//
// 同一 run 的检查点按保存顺序排列:从较早的检查点 Resume 后,新检查点继续追加在后面,
// LatestCheckpoint 总是最后保存的那个。方法名带 Checkpoint 后缀,
// 让同一个存储类型可以同时实现 agent.RunStore(见 contrib/llmcheckpoint)。
// 默认不会自动删除;用 WithAutoDeleteCheckpoints 在成功结束时清理,或自行 DeleteCheckpoints / 配 TTL。
type CheckpointStore interface {
	SaveCheckpoint(ctx context.Context, runID string, cp *Checkpoint) error
	// LatestCheckpoint 返回最后保存的检查点;没有时返回 ErrNoCheckpoint。
	LatestCheckpoint(ctx context.Context, runID string) (*Checkpoint, error)
	// ListCheckpoints 按保存顺序返回全部检查点;没有时返回空切片。
	ListCheckpoints(ctx context.Context, runID string) ([]*Checkpoint, error)
	DeleteCheckpoints(ctx context.Context, runID string) error
}

// MemoryCheckpointStore 是进程内 CheckpointStore,检查点以 JSON 保存,
// 读出的是独立副本,行为与持久化存储一致。适合测试与单副本部署。
type MemoryCheckpointStore struct {
	max  int
	mu   sync.Mutex
	runs map[string][][]byte
}

// MemoryStoreOption 配置 MemoryCheckpointStore。
type MemoryStoreOption func(*MemoryCheckpointStore)

// WithMaxCheckpoints 每个 run 只保留最近 n 个检查点(n<=0 不限)。
// 检查点含完整状态快照,长流程或大消息历史下应设置上限。
func WithMaxCheckpoints(n int) MemoryStoreOption {
	return func(s *MemoryCheckpointStore) { s.max = n }
}

// NewMemoryCheckpointStore 创建内存检查点存储。
func NewMemoryCheckpointStore(opts ...MemoryStoreOption) *MemoryCheckpointStore {
	s := &MemoryCheckpointStore{runs: map[string][][]byte{}}
	for _, o := range opts {
		o(s)
	}
	return s
}

// SaveCheckpoint 实现 CheckpointStore。
func (s *MemoryCheckpointStore) SaveCheckpoint(_ context.Context, runID string, cp *Checkpoint) error {
	raw, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	list := append(s.runs[runID], raw)
	if s.max > 0 && len(list) > s.max {
		list = append([][]byte(nil), list[len(list)-s.max:]...)
	}
	s.runs[runID] = list
	return nil
}

// LatestCheckpoint 实现 CheckpointStore。
func (s *MemoryCheckpointStore) LatestCheckpoint(_ context.Context, runID string) (*Checkpoint, error) {
	s.mu.Lock()
	list := s.runs[runID]
	var raw []byte
	if len(list) > 0 {
		raw = list[len(list)-1]
	}
	s.mu.Unlock()
	if raw == nil {
		return nil, ErrNoCheckpoint
	}
	return DecodeCheckpoint(raw)
}

// ListCheckpoints 实现 CheckpointStore。
func (s *MemoryCheckpointStore) ListCheckpoints(_ context.Context, runID string) ([]*Checkpoint, error) {
	s.mu.Lock()
	list := append([][]byte(nil), s.runs[runID]...)
	s.mu.Unlock()
	out := make([]*Checkpoint, 0, len(list))
	for _, raw := range list {
		cp, err := DecodeCheckpoint(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, cp)
	}
	return out, nil
}

// DeleteCheckpoints 实现 CheckpointStore。
func (s *MemoryCheckpointStore) DeleteCheckpoints(_ context.Context, runID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.runs, runID)
	return nil
}

// DecodeCheckpoint 解码 json.Marshal(*Checkpoint) 的结果,供自定义 CheckpointStore 使用。
func DecodeCheckpoint(raw []byte) (*Checkpoint, error) {
	var cp Checkpoint
	if err := json.Unmarshal(raw, &cp); err != nil {
		return nil, err
	}
	if cp.State == nil {
		cp.State = NewState()
	}
	return &cp, nil
}

func newRunID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "wf-" + hex.EncodeToString(b[:])
}

var _ CheckpointStore = (*MemoryCheckpointStore)(nil)
