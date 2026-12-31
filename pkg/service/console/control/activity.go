package control

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"
)

// Activity 仅放可公开给该方法所有读者的摘要。
type Activity struct {
	ID       string    `json:"id"`
	ParentID string    `json:"parent_id,omitempty"`
	State    string    `json:"state"`
	Message  string    `json:"message,omitempty"`
	Current  int64     `json:"current,omitempty"`
	Total    int64     `json:"total,omitempty"`
	Updated  time.Time `json:"updated"`
}

type Activities struct {
	mu     sync.Mutex
	items  map[string]Activity
	limit  int
	notify func()
}

// NewActivities 注册只读快照。不同权限域应使用不同方法名。
func NewActivities(r *Registry, name string, limit int) (*Activities, error) {
	if limit <= 0 {
		return nil, ErrInvalid
	}
	a := &Activities{items: make(map[string]Activity), limit: limit, notify: func() { r.Changed(name) }}
	err := Register(r, Method{Name: name, Description: "当前活动快照", ReadOnly: true}, func(context.Context, struct{}) (any, error) {
		a.mu.Lock()
		v := make([]Activity, 0, len(a.items))
		for _, item := range a.items {
			v = append(v, item)
		}
		a.mu.Unlock()
		sort.Slice(v, func(i, j int) bool { return v[i].ID < v[j].ID })
		return v, nil
	})
	if err != nil {
		return nil, err
	}
	return a, nil
}
func (a *Activities) Report(v Activity) error {
	if v.ID == "" || v.State == "" {
		return ErrInvalid
	}
	a.mu.Lock()
	if _, ok := a.items[v.ID]; !ok && len(a.items) >= a.limit {
		a.mu.Unlock()
		return errors.New("control: activity limit reached")
	}
	v.Updated = time.Now().UTC()
	a.items[v.ID] = v
	a.mu.Unlock()
	a.notify()
	return nil
}
func (a *Activities) Clear(id string) {
	a.mu.Lock()
	_, ok := a.items[id]
	delete(a.items, id)
	a.mu.Unlock()
	if ok {
		a.notify()
	}
}
