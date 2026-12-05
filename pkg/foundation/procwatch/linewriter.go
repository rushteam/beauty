package procwatch

import (
	"bytes"
	"strings"
	"sync"
	"time"
)

// maxLineBytes 限制单行缓冲:持续输出却从不换行的进程不会让内存无限增长。
const maxLineBytes = 64 << 10

// lineWriter 按 \n 与 \r 切行,保留尾部若干行,并记录最近一次收到输出的时间。
// 以 \r 结尾的行是终端重绘的进度(如 "Receiving objects: 27%"),下一行会覆盖它,
// 尾部因此只留最新进度而不是 20 份同一个计数器。
type lineWriter struct {
	mu       sync.Mutex
	limit    int
	redact   func(string) string
	onLine   func(string, time.Time)
	pending  bytes.Buffer
	lines    []string
	redrawn  bool // lines 最后一行以 \r 结束,会被下一行覆盖
	activity time.Time
}

func newLineWriter(limit int, redact func(string) string, now time.Time) *lineWriter {
	return &lineWriter{limit: limit, redact: redact, activity: now}
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now()
	w.activity = now
	for _, b := range p {
		switch b {
		case '\n', '\r':
			w.endLine(now, b == '\r')
		default:
			w.pending.WriteByte(b)
			if w.pending.Len() >= maxLineBytes {
				w.endLine(now, false)
			}
		}
	}
	return len(p), nil
}

func (w *lineWriter) endLine(now time.Time, redraw bool) {
	line := strings.TrimSpace(w.pending.String())
	w.pending.Reset()
	if line == "" {
		// "\r\n" 中的 \n:上一行是正常结束的行,不是进度重绘。
		if !redraw {
			w.redrawn = false
		}
		return
	}
	if w.redact != nil {
		line = w.redact(line)
	}
	if n := len(w.lines); n > 0 && w.redrawn {
		w.lines[n-1] = line
	} else {
		w.lines = append(w.lines, line)
		if len(w.lines) > w.limit {
			w.lines = w.lines[len(w.lines)-w.limit:]
		}
	}
	w.redrawn = redraw
	if w.onLine != nil {
		w.onLine(line, now)
	}
}

func (w *lineWriter) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.endLine(time.Now(), false)
}

func (w *lineWriter) tail() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.Join(w.lines, "\n")
}

func (w *lineWriter) lastActivity() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.activity
}
