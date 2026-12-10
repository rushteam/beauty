package checkpoint

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// EventLog 是 append-only checkpoint 事件日志。
type EventLog interface {
	AppendEvents(ctx context.Context, runID string, events ...Event) error
	LoadEvents(ctx context.Context, runID string) ([]Event, error)
	EventCount(ctx context.Context, runID string) (int, error)
}

// SequencedAppender 原子追加事件并返回最后一条事件的序号。
type SequencedAppender interface {
	AppendSequenced(ctx context.Context, runID string, events ...Event) (int, error)
}

// EventPage 是按序号从旧到新的一页。Tail 是读取当时日志的最后一条事件类型。
type EventPage struct {
	Events  []Event `json:"events"`
	Cursor  int     `json:"cursor"`
	HasMore bool    `json:"has_more"`
	Tail    Type    `json:"-"`
}

// EventPager 可选地在存储端读取一页。
type EventPager interface {
	LoadEventPage(ctx context.Context, runID string, after, limit int) (EventPage, error)
}

var ErrEventCursor = errors.New("checkpoint: invalid event cursor or limit")

// ReadEventPage 读取 after 之后的事件。旧 EventLog 可以通过完整日志投影相同的序号。
func ReadEventPage(ctx context.Context, log EventLog, runID string, after, limit int) (EventPage, error) {
	if after < 0 || limit < 1 {
		return EventPage{}, ErrEventCursor
	}
	if pager, ok := log.(EventPager); ok {
		return pager.LoadEventPage(ctx, runID, after, limit)
	}
	events, err := log.LoadEvents(ctx, runID)
	if err != nil {
		return EventPage{}, err
	}
	return pageEvents(events, after, limit)
}

func pageEvents(events []Event, after, limit int) (EventPage, error) {
	if after < 0 || after > len(events) || limit < 1 {
		return EventPage{}, ErrEventCursor
	}
	end := after + min(limit, len(events)-after)
	page := EventPage{Events: make([]Event, end-after), Cursor: end, HasMore: end < len(events)}
	copy(page.Events, events[after:end])
	for i := range page.Events {
		page.Events[i].Sequence = after + i + 1
	}
	if len(events) != 0 {
		page.Tail = events[len(events)-1].Type
	}
	return page, nil
}

// AppendSequenced 追加事件并取得顺序号。旧日志可用单写者模式计算序号。
func AppendSequenced(ctx context.Context, log EventLog, runID string, events ...Event) (int, error) {
	if appender, ok := log.(SequencedAppender); ok {
		return appender.AppendSequenced(ctx, runID, events...)
	}
	if err := log.AppendEvents(ctx, runID, events...); err != nil {
		return 0, err
	}
	return log.EventCount(ctx, runID)
}

// MemoryEventLog 是并发安全的内存事件日志。
type MemoryEventLog struct {
	mu     sync.RWMutex
	events map[string][]Event
}

// NewMemoryEventLog 创建内存事件日志。
func NewMemoryEventLog() *MemoryEventLog {
	return &MemoryEventLog{events: map[string][]Event{}}
}

func (l *MemoryEventLog) AppendEvents(ctx context.Context, runID string, events ...Event) error {
	_, err := l.AppendSequenced(ctx, runID, events...)
	return err
}

func (l *MemoryEventLog) AppendSequenced(_ context.Context, runID string, events ...Event) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now().UTC()
	for i := range events {
		if events[i].Timestamp.IsZero() {
			events[i].Timestamp = now
		}
		if events[i].Schema == "" {
			events[i].Schema = SchemaVersion
		}
	}
	l.events[runID] = append(l.events[runID], events...)
	return len(l.events[runID]), nil
}

func (l *MemoryEventLog) LoadEventPage(ctx context.Context, runID string, after, limit int) (EventPage, error) {
	if err := ctx.Err(); err != nil {
		return EventPage{}, err
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return pageEvents(l.events[runID], after, limit)
}

func (l *MemoryEventLog) LoadEvents(_ context.Context, runID string) ([]Event, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	evts, ok := l.events[runID]
	if !ok {
		return nil, nil
	}
	out := make([]Event, len(evts))
	copy(out, evts)
	return out, nil
}

func (l *MemoryEventLog) EventCount(_ context.Context, runID string) (int, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return len(l.events[runID]), nil
}

// DeleteEvents 删除 run 的全部事件(与 RunStore.Delete 联动)。
func (l *MemoryEventLog) DeleteEvents(_ context.Context, runID string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.events, runID)
	return nil
}

// ErrNoEvents 表示 run 无事件日志。
var ErrNoEvents = fmt.Errorf("checkpoint: no events")
