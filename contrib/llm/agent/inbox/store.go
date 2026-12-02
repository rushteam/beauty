// Package inbox 是 agent 之间的持久信箱:消息先落存储再投递,
// 只有在接收方一次成功的 turn 结束后才记为已送达(at-least-once)。
//
// 投递类别:
//   - Steer:接收方运行中时在下一次模型调用前插入;空闲时(配合 Worker)唤起一轮。
//   - Queued:不打断当前运行;空闲时(配合 Worker)单独唤起一轮。
//   - NextTurn:不唤起,只在接收方下一次被别的原因运行时出现在摘要里。
//
// 状态流转 pending → delivered → done。模型看到的是有界摘要而非正文,
// 需要时用 message_read 读全文,处理完用 message_complete 标记完成。
package inbox

import (
	"context"
	"errors"
	"time"
)

// Delivery 是消息的投递类别。
type Delivery string

const (
	Steer    Delivery = "steer"
	Queued   Delivery = "queued"
	NextTurn Delivery = "next_turn"
)

func (d Delivery) valid() bool {
	return d == Steer || d == Queued || d == NextTurn
}

// Status 是消息状态。
type Status string

const (
	Pending   Status = "pending"
	Delivered Status = "delivered"
	Done      Status = "done"
)

var (
	ErrNotFound  = errors.New("inbox: message not found")
	ErrConflict  = errors.New("inbox: concurrent update conflict")
	ErrStale     = errors.New("inbox: message revision changed, read it again")
	ErrLimit     = errors.New("inbox: limit exceeded")
	ErrForbidden = errors.New("inbox: not allowed")
)

// Message 是一条信箱消息。
type Message struct {
	ID       string   `json:"id"`
	From     string   `json:"from"`
	To       string   `json:"to"`
	Subject  string   `json:"subject,omitempty"`
	Body     string   `json:"body"`
	Delivery Delivery `json:"delivery"`
	Status   Status   `json:"status"`
	// Key 非空时,发送方对同一接收方、同一 Key 的未送达消息做原地替换而不是新增。
	Key string `json:"key,omitempty"`
	// Revision 是内容修订号:创建为 1,内容替换或 Defer 时加 1。
	// Complete/Defer 必须携带当前 Revision,防止对已变更的消息做过期操作。
	Revision uint64 `json:"revision"`
	// Version 是存储层的 CAS 版本,每次写入加 1,由 Store 维护。
	Version   uint64    `json:"-"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// NotBefore 之前消息不参与投递(Defer 设置)。
	NotBefore time.Time `json:"not_before,omitzero"`
	// ReadAt 是最近一次 message_read 的时间。
	ReadAt time.Time `json:"read_at,omitzero"`
}

// Ref 指向消息的某个修订。
type Ref struct {
	ID       string `json:"id"`
	Revision uint64 `json:"revision"`
}

// Ref 返回消息当前修订的引用。
func (m Message) Ref() Ref { return Ref{ID: m.ID, Revision: m.Revision} }

// Query 是 List 的过滤条件,空字段表示不过滤。
type Query struct {
	To         string
	From       string
	Key        string
	Statuses   []Status
	Deliveries []Delivery
	// ReadyAt 非零时只返回 NotBefore 不晚于它的消息。
	ReadyAt time.Time
	// Limit<=0 表示不限。
	Limit int
}

// Update 是一次条件写入:仅当存储中的 Version 等于 ExpectedVersion 时才写入 Message。
type Update struct {
	ExpectedVersion uint64
	Message         Message
}

// Store 是信箱的持久层。实现必须并发安全。
type Store interface {
	// Insert 写入新消息并把 Version 置为 1;ID 已存在时返回错误。
	Insert(ctx context.Context, m Message) error
	// Get 按 ID 读取;不存在返回 ErrNotFound。
	Get(ctx context.Context, id string) (Message, error)
	// List 按 CreatedAt、ID 升序返回匹配的消息。
	List(ctx context.Context, q Query) ([]Message, error)
	// Apply 原子地应用一批条件写入,写入后 Version 为 ExpectedVersion+1。
	// 任一条 Version 不符时整批不生效并返回 ErrConflict。
	Apply(ctx context.Context, updates []Update) error
}

// Notifier 是 Store 的可选扩展,用于在有新写入时立即唤醒 Worker,而不必等轮询。
type Notifier interface {
	// Changed 返回一个 channel,在下一次有发往 to 的消息被写入时关闭。
	Changed(to string) <-chan struct{}
}
