// Package mux 在一条有序字节流上复用多个消息流。使用 framing 的大端长度头，
// payload 前四字节是大端流 ID，0 保留给控制消息。两端需要显式约定该格式。
// 不负责连接、鉴权、重传或远端流量控制。已写入底层的字节无法抢占。
package mux

import (
	"container/list"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"sync"

	"github.com/rushteam/beauty/pkg/transport/framing"
)

const MaxPayload = 64 << 10

var (
	ErrFull         = errors.New("mux: queue full")
	ErrInvalidFrame = errors.New("mux: missing stream ID")
	codec           = framing.New(framing.WithMaxFrameSize(MaxPayload + 4))
)

type Frame struct {
	Stream uint32
	Data   []byte
}

// Read 从单个读协程调用，可在长连接外层使用 bufio.Reader。
func Read(r io.Reader) (Frame, error) {
	b, err := codec.ReadFrame(r)
	if err != nil {
		return Frame{}, err
	}
	if len(b) < 4 {
		return Frame{}, ErrInvalidFrame
	}
	return Frame{Stream: binary.BigEndian.Uint32(b), Data: b[4:]}, nil
}

// Write 由连接的唯一写协程调用。写入失败后应关闭连接。
func Write(w io.Writer, f Frame) error {
	if len(f.Data) > MaxPayload {
		return framing.ErrFrameTooLarge
	}
	b := make([]byte, 4+len(f.Data))
	binary.BigEndian.PutUint32(b, f.Stream)
	copy(b[4:], f.Data)
	return codec.WriteFrame(w, b)
}

type lane struct {
	id      uint32
	pending [][]byte
	pos     *list.Element
}

// Queue 支持多生产者和单消费者。各流内部 FIFO，普通流按帧轮转。
// 控制流有独立的容量，存在普通流时每连续发送 burst 个控制帧要让出一个位置。
type Queue struct {
	mu                               sync.Mutex
	lanes                            map[uint32]*lane
	active                           list.List
	maxStreams, depth, burst, streak int
	wake                             chan struct{}
	closed                           bool
}

// New 对普通流数量及各流的排队帧数分别设限。三项均须为正。
func New(maxStreams, depth, burst int) *Queue {
	if maxStreams < 1 || depth < 1 || burst < 1 {
		panic("mux: limits must be positive")
	}
	return &Queue{lanes: make(map[uint32]*lane), maxStreams: maxStreams, depth: depth, burst: burst, wake: make(chan struct{}, 1)}
}

// TrySend 成功时复制数据，满时返回 ErrFull，已有帧不会丢失。
func (q *Queue) TrySend(f Frame) error {
	if len(f.Data) > MaxPayload {
		return framing.ErrFrameTooLarge
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return io.ErrClosedPipe
	}
	l := q.lanes[f.Stream]
	if l == nil {
		if f.Stream != 0 && q.active.Len() >= q.maxStreams {
			return ErrFull
		}
		l = &lane{id: f.Stream}
		if f.Stream != 0 {
			l.pos = q.active.PushBack(l)
		}
		q.lanes[f.Stream] = l
	}
	if len(l.pending) >= q.depth {
		return ErrFull
	}
	l.pending = append(l.pending, append([]byte(nil), f.Data...))
	select {
	case q.wake <- struct{}{}:
	default:
	}
	return nil
}

func (q *Queue) remove(l *lane) {
	if l.pos != nil {
		q.active.Remove(l.pos)
		if q.active.Len() == 0 {
			q.streak = 0
		}
	}
	delete(q.lanes, l.id)
}

// Reset 只丢弃本地尚未取出的帧。
func (q *Queue) Reset(id uint32) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	l := q.lanes[id]
	if l == nil {
		return 0
	}
	q.remove(l)
	return len(l.pending)
}

// Close 拒绝新帧，Next 排空后返回 io.EOF。
func (q *Queue) Close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.closed {
		q.closed = true
		close(q.wake)
	}
}

func (q *Queue) pop() (Frame, bool, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	l := q.lanes[0]
	if q.active.Len() > 0 && (l == nil || q.streak >= q.burst) {
		l = q.active.Front().Value.(*lane)
		q.active.MoveToBack(l.pos)
		q.streak = 0
	} else if l != nil {
		// 只有普通流在等待时才计算连续优先发送的帧数。
		if q.active.Len() > 0 && q.streak < q.burst {
			q.streak++
		}
	} else {
		return Frame{}, false, q.closed
	}
	f := Frame{Stream: l.id, Data: l.pending[0]}
	l.pending[0] = nil
	l.pending = l.pending[1:]
	if len(l.pending) == 0 {
		q.remove(l)
	}
	return f, true, false
}

func (q *Queue) Next(ctx context.Context) (Frame, error) {
	for {
		if err := ctx.Err(); err != nil {
			return Frame{}, err
		}
		if f, ok, closed := q.pop(); ok {
			return f, nil
		} else if closed {
			return Frame{}, io.EOF
		}
		select {
		case <-ctx.Done():
			return Frame{}, ctx.Err()
		case <-q.wake:
		}
	}
}
