package inbox

import (
	"context"
	"fmt"
	"slices"
	"sync"
)

// MemoryStore 是进程内 Store 实现,适合测试和单进程部署;进程重启后消息丢失。
type MemoryStore struct {
	mu      sync.Mutex
	msgs    map[string]Message
	waiters map[string]chan struct{}
}

var (
	_ Store    = (*MemoryStore)(nil)
	_ Notifier = (*MemoryStore)(nil)
)

// NewMemoryStore 创建内存 Store。
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{msgs: map[string]Message{}, waiters: map[string]chan struct{}{}}
}

func (s *MemoryStore) Insert(_ context.Context, m Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.msgs[m.ID]; ok {
		return fmt.Errorf("inbox: message %s already exists", m.ID)
	}
	m.Version = 1
	s.msgs[m.ID] = m
	s.notifyLocked(m.To)
	return nil
}

func (s *MemoryStore) Get(_ context.Context, id string) (Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.msgs[id]
	if !ok {
		return Message{}, ErrNotFound
	}
	return m, nil
}

func (s *MemoryStore) List(_ context.Context, q Query) ([]Message, error) {
	s.mu.Lock()
	var out []Message
	for _, m := range s.msgs {
		if q.match(m) {
			out = append(out, m)
		}
	}
	s.mu.Unlock()
	slices.SortFunc(out, compareMessages)
	if q.Limit > 0 && len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}

func (s *MemoryStore) Apply(_ context.Context, updates []Update) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, u := range updates {
		cur, ok := s.msgs[u.Message.ID]
		if !ok {
			return ErrNotFound
		}
		if cur.Version != u.ExpectedVersion {
			return ErrConflict
		}
	}
	for _, u := range updates {
		m := u.Message
		m.Version = u.ExpectedVersion + 1
		s.msgs[m.ID] = m
		s.notifyLocked(m.To)
	}
	return nil
}

func (s *MemoryStore) Changed(to string) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch, ok := s.waiters[to]
	if !ok {
		ch = make(chan struct{})
		s.waiters[to] = ch
	}
	return ch
}

func (s *MemoryStore) notifyLocked(to string) {
	if ch, ok := s.waiters[to]; ok {
		close(ch)
		delete(s.waiters, to)
	}
}

func (q Query) match(m Message) bool {
	if q.To != "" && m.To != q.To {
		return false
	}
	if q.From != "" && m.From != q.From {
		return false
	}
	if q.Key != "" && m.Key != q.Key {
		return false
	}
	if len(q.Statuses) > 0 && !slices.Contains(q.Statuses, m.Status) {
		return false
	}
	if len(q.Deliveries) > 0 && !slices.Contains(q.Deliveries, m.Delivery) {
		return false
	}
	if !q.ReadyAt.IsZero() && m.NotBefore.After(q.ReadyAt) {
		return false
	}
	return true
}

func compareMessages(a, b Message) int {
	if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
		return c
	}
	if a.ID < b.ID {
		return -1
	}
	if a.ID > b.ID {
		return 1
	}
	return 0
}
