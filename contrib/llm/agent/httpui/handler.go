// Package httpui 把 Agent 运行事件转为 SSE(checkpoint beauty.agent.v1 schema),供 HITL 前端消费。
package httpui

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"net/http"
	"time"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/llm/agent/checkpoint"
)

// Handler 把 agent 流式事件以 SSE 推送给客户端。
type Handler struct {
	Agent agent.Agent
	Name  string
	Store agent.RunStore
}

func (h *Handler) agentName() string {
	if h.Name != "" {
		return h.Name
	}
	return h.Agent.Info().Name
}

// RunRequest 是 POST /run 的请求体。
type RunRequest struct {
	Model    string        `json:"model"`
	System   string        `json:"system,omitempty"`
	Messages []llm.Message `json:"messages"`
}

// ContinueRequest 是 POST /continue 的请求体。
type ContinueRequest struct {
	RunID       string             `json:"run_id"`
	Resolutions []agent.Resolution `json:"resolutions"`
}

// ServeHTTP 路由:
//   - POST /run       → Run SSE
//   - POST /continue  → Continue SSE
//   - GET  /events        → SSE 回放或订阅
//   - GET  /events/page   → 历史 JSON 分页
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/run":
		h.serveRun(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/continue":
		h.serveContinue(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/events":
		h.serveReplay(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/events/page":
		h.serveEventPage(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (h *Handler) serveRun(w http.ResponseWriter, r *http.Request) {
	var body RunRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	req := llm.Request{Model: body.Model, System: body.System, Messages: body.Messages}
	if err := StreamAgentRun(r.Context(), w, h.Agent, h.agentName(), h.Store, req); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (h *Handler) serveContinue(w http.ResponseWriter, r *http.Request) {
	var body ContinueRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if body.RunID == "" {
		http.Error(w, "run_id required", http.StatusBadRequest)
		return
	}
	if err := StreamAgentContinue(r.Context(), w, h.Agent, h.agentName(), h.Store, body.RunID, body.Resolutions); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// StreamAgentRun 执行 Run 并把事件写成 SSE。
func StreamAgentRun(ctx context.Context, w http.ResponseWriter, a agent.Agent, name string, store agent.RunStore, req llm.Request) error {
	return streamAgent(ctx, w, name, store, func(runCtx context.Context) iter.Seq2[agent.Event, error] {
		return a.Run(runCtx, req)
	})
}

// StreamAgentContinue 执行 Continue 并把事件写成 SSE。
func StreamAgentContinue(ctx context.Context, w http.ResponseWriter, a agent.Agent, name string, store agent.RunStore, runID string, resolutions []agent.Resolution) error {
	return streamAgent(ctx, w, name, store, func(runCtx context.Context) iter.Seq2[agent.Event, error] {
		return a.Continue(runCtx, runID, resolutions)
	})
}

func streamAgent(ctx context.Context, w http.ResponseWriter, name string, store agent.RunStore, run func(context.Context) iter.Seq2[agent.Event, error]) error {
	_, err := prepareSSE(w)
	if err != nil {
		return err
	}
	log, durable := store.(checkpoint.EventLog)
	runCtx := ctx
	if durable {
		if err := ctx.Err(); err != nil {
			return err
		}
		runCtx = context.WithoutCancel(ctx)
		if deadline, ok := ctx.Deadline(); ok {
			var cancel context.CancelFunc
			runCtx, cancel = context.WithDeadline(runCtx, deadline)
			defer cancel()
		}
	}
	controller := http.NewResponseController(w)
	frame := checkpoint.Frame{AgentName: name}
	connected := true
	for ev, runErr := range run(runCtx) {
		if runErr != nil {
			ev.Type, ev.Err = agent.EventError, runErr
		}
		previousID := frame.RunID
		if ev.RunID != "" {
			frame.RunID = ev.RunID
		} else {
			ev.RunID = frame.RunID
		}
		ce, recorded := ev.RecordedCheckpoint(log)
		if !recorded {
			ce = agent.AgentEventToCheckpoint(ev, frame)
		}
		if durable && !recorded && ce.RunID != "" && (runErr == nil || previousID == ce.RunID) {
			writeCtx := runCtx
			if runCtx.Err() != nil {
				var cancel context.CancelFunc
				writeCtx, cancel = context.WithTimeout(context.WithoutCancel(runCtx), 5*time.Second)
				ce.Sequence, err = checkpoint.AppendSequenced(writeCtx, log, ce.RunID, ce)
				cancel()
			} else {
				ce.Sequence, err = checkpoint.AppendSequenced(writeCtx, log, ce.RunID, ce)
			}
			if err != nil {
				return fmt.Errorf("httpui: append checkpoint event: %w", err)
			}
		}
		if connected && (ctx.Err() == nil || !durable) {
			if err = checkpoint.WriteSSE(w, ce); err == nil {
				err = controller.Flush()
			}
			if err != nil {
				if !durable {
					return err
				}
				connected = false
			}
		}
		if runErr != nil {
			return nil
		}
	}
	return nil
}

// WriteEventsSSE 把 checkpoint 事件序列写成 SSE(回放/审计)。
func WriteEventsSSE(w http.ResponseWriter, events []checkpoint.Event) error {
	fl, err := prepareSSE(w)
	if err != nil {
		return err
	}
	for _, ev := range events {
		if err := checkpoint.WriteSSE(w, ev); err != nil {
			return err
		}
		fl.Flush()
	}
	return nil
}

func prepareSSE(w http.ResponseWriter) (http.Flusher, error) {
	fl, ok := w.(http.Flusher)
	if !ok {
		return nil, fmt.Errorf("httpui: ResponseWriter does not support Flush")
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	return fl, nil
}
