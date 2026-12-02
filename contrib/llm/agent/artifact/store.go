package artifact

import (
	"context"
	"errors"
	"sync"
)

// ErrNotFound 表示 artifact 不存在(从未写入或已被淘汰)。
var ErrNotFound = errors.New("artifact: not found")

// Store 保存 artifact 原文。id 由 Offloader 按内容哈希生成,同 id 必为同一内容,
// 重复 Put 可直接覆盖或忽略。实现须并发安全。
type Store interface {
	Put(ctx context.Context, id string, data []byte) error
	// Get 不存在时返回 ErrNotFound。
	Get(ctx context.Context, id string) ([]byte, error)
}

// DefaultMemoryBytes 是 NewMemoryStore 未指定上限时的总容量。
const DefaultMemoryBytes = 64 << 20

// MemoryStore 是进程内 Store:总字节数超过上限时按写入顺序淘汰最旧的 artifact。
type MemoryStore struct {
	mu    sync.Mutex
	max   int64
	size  int64
	items map[string][]byte
	order []string
}

// NewMemoryStore 创建总容量为 maxBytes 的内存 Store;maxBytes<=0 时用 DefaultMemoryBytes。
func NewMemoryStore(maxBytes int64) *MemoryStore {
	if maxBytes <= 0 {
		maxBytes = DefaultMemoryBytes
	}
	return &MemoryStore{max: maxBytes, items: map[string][]byte{}}
}

// Put 实现 Store。单个超过总容量的 artifact 也会写入,并淘汰其它全部内容。
func (s *MemoryStore) Put(_ context.Context, id string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.items[id]; ok {
		return nil
	}
	s.items[id] = append([]byte(nil), data...)
	s.order = append(s.order, id)
	s.size += int64(len(data))
	for s.size > s.max && len(s.order) > 1 {
		old := s.order[0]
		s.order = s.order[1:]
		s.size -= int64(len(s.items[old]))
		delete(s.items, old)
	}
	return nil
}

// Get 实现 Store。返回的切片调用方不得修改。
func (s *MemoryStore) Get(_ context.Context, id string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.items[id]
	if !ok {
		return nil, ErrNotFound
	}
	return data, nil
}
