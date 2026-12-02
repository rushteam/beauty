package inbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"
)

const (
	defaultMaxBody           = 16 << 10
	defaultMaxPendingPerPeer = 20
	defaultSendRate          = 30
	defaultSendWindow        = 10 * time.Second
	maxDefer                 = 7 * 24 * time.Hour
	casRetries               = 5
)

// Box 是某个 agent(Owner)视角的信箱:发信、查看、读取、完成、延后。
// 零值字段使用默认上限;发送频率限制只在本进程内生效。
type Box struct {
	Store Store
	Owner string
	// MaxBody 是正文字节上限,默认 16KiB。大内容应存到别处(如 artifact)再发引用。
	MaxBody int
	// MaxPendingPerPeer 是 Owner 发给同一接收方、尚未完成的消息数上限,默认 20。
	MaxPendingPerPeer int
	// SendRate/SendWindow:每个窗口内最多发送条数,默认 10s 内 30 条。
	SendRate   int
	SendWindow time.Duration
	// Authorize 在发送前校验 from→to 是否允许;nil 表示允许(发给自己除外)。
	Authorize func(ctx context.Context, from, to string) error
	// Now 用于测试注入时钟,默认 time.Now。
	Now func() time.Time

	mu   sync.Mutex
	sent []time.Time
}

// Outgoing 是待发送的消息。
type Outgoing struct {
	To       string
	Subject  string
	Body     string
	Delivery Delivery // 默认 Queued
	Key      string
}

func (b *Box) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

func (b *Box) maxBody() int {
	if b.MaxBody > 0 {
		return b.MaxBody
	}
	return defaultMaxBody
}

func (b *Box) maxPending() int {
	if b.MaxPendingPerPeer > 0 {
		return b.MaxPendingPerPeer
	}
	return defaultMaxPendingPerPeer
}

// allowSend 按滑动窗口限流,通过时记一次发送。
func (b *Box) allowSend(now time.Time) bool {
	rate, window := b.SendRate, b.SendWindow
	if rate <= 0 {
		rate = defaultSendRate
	}
	if window <= 0 {
		window = defaultSendWindow
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	cut := 0
	for cut < len(b.sent) && now.Sub(b.sent[cut]) >= window {
		cut++
	}
	b.sent = b.sent[cut:]
	if len(b.sent) >= rate {
		return false
	}
	b.sent = append(b.sent, now)
	return true
}

// Send 发送消息。带 Key 时若存在同接收方、同 Key 的未送达消息则原地替换(Revision+1)。
func (b *Box) Send(ctx context.Context, o Outgoing) (Message, error) {
	if o.To == "" {
		return Message{}, errors.New("inbox: recipient is required")
	}
	if o.Delivery == "" {
		o.Delivery = Queued
	}
	if !o.Delivery.valid() {
		return Message{}, fmt.Errorf("inbox: unknown delivery %q", o.Delivery)
	}
	if len(o.Body)+len(o.Subject) > b.maxBody() {
		return Message{}, fmt.Errorf("%w: message is %d bytes, max %d; store large content elsewhere and send a reference", ErrLimit, len(o.Body)+len(o.Subject), b.maxBody())
	}
	if b.Authorize != nil {
		if err := b.Authorize(ctx, b.Owner, o.To); err != nil {
			return Message{}, fmt.Errorf("%w: %w", ErrForbidden, err)
		}
	} else if o.To == b.Owner {
		return Message{}, fmt.Errorf("%w: cannot send to yourself", ErrForbidden)
	}
	now := b.now()
	if !b.allowSend(now) {
		return Message{}, fmt.Errorf("%w: sending too fast, retry later", ErrLimit)
	}

	if o.Key != "" {
		for range casRetries {
			olds, err := b.Store.List(ctx, Query{To: o.To, From: b.Owner, Key: o.Key, Statuses: []Status{Pending}, Limit: 1})
			if err != nil {
				return Message{}, err
			}
			if len(olds) == 0 {
				break
			}
			m := olds[0]
			expected := m.Version
			m.Subject, m.Body, m.Delivery = o.Subject, o.Body, o.Delivery
			m.Revision++
			m.UpdatedAt = now
			m.NotBefore, m.ReadAt = time.Time{}, time.Time{}
			err = b.Store.Apply(ctx, []Update{{ExpectedVersion: expected, Message: m}})
			if err == nil {
				return m, nil
			}
			if !errors.Is(err, ErrConflict) && !errors.Is(err, ErrNotFound) {
				return Message{}, err
			}
		}
	}

	open, err := b.Store.List(ctx, Query{To: o.To, From: b.Owner, Statuses: []Status{Pending, Delivered}, Limit: b.maxPending()})
	if err != nil {
		return Message{}, err
	}
	if len(open) >= b.maxPending() {
		return Message{}, fmt.Errorf("%w: %d unfinished messages already sent to %s", ErrLimit, len(open), o.To)
	}
	m := Message{
		ID:        newID(),
		From:      b.Owner,
		To:        o.To,
		Subject:   o.Subject,
		Body:      o.Body,
		Delivery:  o.Delivery,
		Status:    Pending,
		Key:       o.Key,
		Revision:  1,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := b.Store.Insert(ctx, m); err != nil {
		return Message{}, err
	}
	m.Version = 1
	return m, nil
}

// ListOptions 是 List 的过滤条件。
type ListOptions struct {
	Status Status // 空表示 pending 与 delivered
	From   string
	Limit  int // 默认 50,最多 100
}

// List 列出发给 Owner 的消息。
func (b *Box) List(ctx context.Context, opt ListOptions) ([]Message, error) {
	q := Query{To: b.Owner, From: opt.From, Limit: opt.Limit}
	if opt.Status != "" {
		q.Statuses = []Status{opt.Status}
	} else {
		q.Statuses = []Status{Pending, Delivered}
	}
	if q.Limit <= 0 {
		q.Limit = 50
	}
	q.Limit = min(q.Limit, 100)
	return b.Store.List(ctx, q)
}

// Ready 返回当前可投递的 pending 消息;deliveries 为空表示所有类别。
func (b *Box) Ready(ctx context.Context, limit int, deliveries ...Delivery) ([]Message, error) {
	return b.Store.List(ctx, Query{
		To:         b.Owner,
		Statuses:   []Status{Pending},
		Deliveries: deliveries,
		ReadyAt:    b.now(),
		Limit:      limit,
	})
}

// get 读取发给 Owner 的消息;别人的消息按不存在处理。
func (b *Box) get(ctx context.Context, id string) (Message, error) {
	m, err := b.Store.Get(ctx, id)
	if err != nil {
		return Message{}, err
	}
	if m.To != b.Owner {
		return Message{}, ErrNotFound
	}
	return m, nil
}

// Read 读取全文并记录 ReadAt。ReadAt 写入因并发冲突失败时仍返回内容。
func (b *Box) Read(ctx context.Context, id string) (Message, error) {
	m, err := b.get(ctx, id)
	if err != nil {
		return Message{}, err
	}
	upd := m
	upd.ReadAt = b.now()
	switch err := b.Store.Apply(ctx, []Update{{ExpectedVersion: m.Version, Message: upd}}); {
	case err == nil:
		upd.Version++
		return upd, nil
	case errors.Is(err, ErrConflict):
		return m, nil
	default:
		return Message{}, err
	}
}

// Complete 原子地把一批消息标记为 done。任一条修订号不符时整批不生效并返回 ErrStale;
// 已是 done 的同修订消息视为成功。
func (b *Box) Complete(ctx context.Context, refs ...Ref) error {
	if len(refs) == 0 {
		return nil
	}
	for range casRetries {
		updates := make([]Update, 0, len(refs))
		now := b.now()
		for _, r := range refs {
			m, err := b.get(ctx, r.ID)
			if err != nil {
				return fmt.Errorf("%s: %w", r.ID, err)
			}
			if m.Revision != r.Revision {
				return fmt.Errorf("%s: %w (current revision %d)", r.ID, ErrStale, m.Revision)
			}
			if m.Status == Done {
				continue
			}
			expected := m.Version
			m.Status, m.UpdatedAt = Done, now
			updates = append(updates, Update{ExpectedVersion: expected, Message: m})
		}
		if len(updates) == 0 {
			return nil
		}
		err := b.Store.Apply(ctx, updates)
		if !errors.Is(err, ErrConflict) {
			return err
		}
	}
	return ErrConflict
}

// Defer 把消息退回 pending 并在 after 之后重新投递,返回新修订。
func (b *Box) Defer(ctx context.Context, ref Ref, after time.Duration) (Message, error) {
	after = min(max(after, time.Second), maxDefer)
	for range casRetries {
		m, err := b.get(ctx, ref.ID)
		if err != nil {
			return Message{}, err
		}
		if m.Revision != ref.Revision {
			return Message{}, fmt.Errorf("%w (current revision %d)", ErrStale, m.Revision)
		}
		if m.Status == Done {
			return Message{}, fmt.Errorf("inbox: message %s is already done", m.ID)
		}
		expected := m.Version
		now := b.now()
		m.Status = Pending
		m.Revision++
		m.NotBefore = now.Add(after)
		m.UpdatedAt = now
		err = b.Store.Apply(ctx, []Update{{ExpectedVersion: expected, Message: m}})
		if err == nil {
			m.Version = expected + 1
			return m, nil
		}
		if !errors.Is(err, ErrConflict) {
			return Message{}, err
		}
	}
	return Message{}, ErrConflict
}

// MarkDelivered 把仍处于 pending 且修订号一致的消息标为 delivered;其余跳过。
func (b *Box) MarkDelivered(ctx context.Context, refs ...Ref) error {
	var firstErr error
	for _, r := range refs {
		for range casRetries {
			m, err := b.get(ctx, r.ID)
			if errors.Is(err, ErrNotFound) {
				break
			}
			if err != nil {
				firstErr = cmpErr(firstErr, err)
				break
			}
			if m.Status != Pending || m.Revision != r.Revision {
				break
			}
			expected := m.Version
			m.Status, m.UpdatedAt = Delivered, b.now()
			err = b.Store.Apply(ctx, []Update{{ExpectedVersion: expected, Message: m}})
			if err == nil {
				break
			}
			if !errors.Is(err, ErrConflict) {
				firstErr = cmpErr(firstErr, err)
				break
			}
		}
	}
	return firstErr
}

func cmpErr(first, err error) error {
	if first != nil {
		return first
	}
	return err
}

func newID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "msg_" + hex.EncodeToString(b[:])
}
