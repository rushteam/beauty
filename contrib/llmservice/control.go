package llmservice

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/rushteam/beauty/contrib/llm/agent/checkpoint"
	"github.com/rushteam/beauty/contrib/llm/agent/httpui"
)

var (
	ErrUnsupported = errors.New("llmservice: run control unsupported")
	ErrNoEvents    = errors.New("llmservice: no recorded events")
)

// RunInfo 仅描述最后一次观测。非终态记录不代表 worker 仍在线。
type RunInfo struct {
	RunID     string          `json:"run_id"`
	Cursor    int             `json:"cursor"`
	LastEvent checkpoint.Type `json:"last_event"`
	Updated   time.Time       `json:"updated"`
}

// Inspect 不返回消息、工具参数、模型输出或错误详情。
func (s *AgentService) Inspect(ctx context.Context, id string) (RunInfo, error) {
	if err := ctx.Err(); err != nil {
		return RunInfo{}, err
	}
	log, ok := s.store.(checkpoint.EventLog)
	if !ok {
		return RunInfo{}, ErrUnsupported
	}
	if id == "" {
		return RunInfo{}, ErrNoEvents
	}
	n, err := log.EventCount(ctx, id)
	if err != nil {
		return RunInfo{}, err
	}
	if n == 0 {
		return RunInfo{}, ErrNoEvents
	}
	p, err := checkpoint.ReadEventPage(ctx, log, id, n-1, 1)
	if err != nil {
		return RunInfo{}, err
	}
	if len(p.Events) == 0 {
		return RunInfo{}, ErrNoEvents
	}
	e := p.Events[0]
	return RunInfo{RunID: id, Cursor: p.Cursor, LastEvent: e.Type, Updated: e.Timestamp}, nil
}

// Wait 等待暂停、结束或失败。上下文仅控制等待者，调用者应设置期限。
func (s *AgentService) Wait(ctx context.Context, id string) (RunInfo, error) {
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return RunInfo{}, err
		}
		v, err := s.Inspect(ctx, id)
		if err != nil {
			return RunInfo{}, err
		}
		switch v.LastEvent {
		case checkpoint.TypeRunPaused, checkpoint.TypeRunCompleted, checkpoint.TypeRunError:
			return v, nil
		}
		select {
		case <-ctx.Done():
			return RunInfo{}, ctx.Err()
		case <-tick.C:
		}
	}
}

// Cancel 显式请求取消。成功表示已接受请求，不保证执行已经结束。
func (s *AgentService) Cancel(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c, ok := s.agent.(interface {
		Cancel(context.Context, string) error
	})
	if !ok || id == "" {
		return ErrUnsupported
	}
	return c.Cancel(ctx, id)
}

// Attach 是独立的只读 SSE 入口。调用方须逐个授权 run_id（事件可能包含敏感内容）。
// 复用 checkpoint 游标、Last-Event-ID 和心跳，不触发 Run/Continue。
// 多节点使用共享事件存储，或在外层将请求路由到持有日志的节点。
func (s *AgentService) Attach(allow func(context.Context, string) bool) http.Handler {
	h := &httpui.Handler{Store: s.store}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || len(q["after"]) > 1 || len(q["limit"]) > 1 || len(r.Header.Values("Last-Event-ID")) > 1 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		id := q.Get("run_id")
		authorized := func() bool { return r.Context().Err() == nil && allow != nil && allow(r.Context(), id) }
		if len(q["run_id"]) != 1 || id == "" || !authorized() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		q.Set("follow", "true")
		req := r.Clone(r.Context())
		req.URL.Path = "/events"
		req.URL.RawPath = ""
		req.URL.RawQuery = q.Encode()
		// httpui 负责回放和游标。输出前再检查授权，以覆盖同一页内的权限撤销。
		stream := &attachWriter{ResponseWriter: w, controller: http.NewResponseController(w), allowed: authorized}
		defer stream.controller.SetWriteDeadline(time.Time{})
		h.ServeHTTP(stream, req)
	})
}

// attachWriter 限制慢读者的单次写入时间，隐藏底层存储返回的错误详情。
type attachWriter struct {
	http.ResponseWriter
	controller *http.ResponseController
	allowed    func() bool
	failed     bool
}

func (w *attachWriter) WriteHeader(code int) {
	if code >= 500 {
		w.failed = true
		http.Error(w.ResponseWriter, http.StatusText(code), code)
		return
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *attachWriter) Write(p []byte) (int, error) {
	if w.failed || !w.allowed() {
		return 0, http.ErrAbortHandler
	}
	_ = w.controller.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return w.ResponseWriter.Write(p)
}

func (w *attachWriter) FlushError() error {
	_ = w.controller.SetWriteDeadline(time.Now().Add(10 * time.Second))
	// 空闲等待期间清除写期限，下一次心跳可能晚于写超时。
	defer w.controller.SetWriteDeadline(time.Time{})
	return w.controller.Flush()
}

func (w *attachWriter) Flush() { _ = w.FlushError() }
