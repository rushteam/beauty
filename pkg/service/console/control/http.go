package control

import (
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/rushteam/beauty/pkg/api/authz"
	"github.com/rushteam/beauty/pkg/transport/sse"
)

// Handler 挂载到独立管理端口或经过认证的路由组。事件允许丢失，重连需重新拉取快照。
func (r *Registry) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /methods", func(w http.ResponseWriter, q *http.Request) {
		methods := r.List(q.Context())
		r.record(q.Context(), "list", "methods", true, nil)
		write(w, methods, nil)
	})
	mux.HandleFunc("GET /methods/{name}", func(w http.ResponseWriter, q *http.Request) {
		m, err := r.Describe(q.Context(), q.PathValue("name"))
		r.record(q.Context(), "describe", q.PathValue("name"), true, err)
		write(w, m, err)
	})
	mux.HandleFunc("POST /methods/{name}", func(w http.ResponseWriter, q *http.Request) {
		b, err := io.ReadAll(http.MaxBytesReader(w, q.Body, MaxInput))
		if err != nil {
			r.record(q.Context(), "call", q.PathValue("name"), false, ErrInvalid)
			write(w, nil, ErrInvalid)
			return
		}
		out, err := r.Call(q.Context(), q.PathValue("name"), b)
		write(w, out, err)
	})
	mux.HandleFunc("GET /events", r.events)
	return http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		sub, ok := authz.SubjectFromContext(q.Context())
		if !ok || sub.ID == "" || r.auth == nil || r.sink == nil {
			write(w, nil, ErrDenied)
			return
		}
		mux.ServeHTTP(w, q)
	})
}
func write(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		v = map[string]string{"error": err.Error()}
	}
	w.WriteHeader(status(err))
	_ = json.NewEncoder(w).Encode(v)
}

func (r *Registry) events(w http.ResponseWriter, q *http.Request) {
	if q.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	ctx := q.Context()
	if !r.allowed(ctx, Watch, "events") {
		r.record(ctx, "subscribe", "events", true, ErrDenied)
		write(w, nil, ErrDenied)
		return
	}
	r.record(ctx, "subscribe", "events", true, nil)
	ch, stop := r.changes.Subscribe(ctx)
	defer stop()
	sse.Handler(func(_ *http.Request, sink sse.Sink) error {
		tick := time.NewTicker(15 * time.Second)
		defer tick.Stop()
		if err := sink.Comment("connected"); err != nil {
			return err
		}
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-tick.C:
				if !r.allowed(ctx, Watch, "events") {
					return nil
				}
				if err := sink.Comment("heartbeat"); err != nil {
					return err
				}
			case name, ok := <-ch:
				if !ok || !r.allowed(ctx, Watch, "events") {
					return nil
				}
				if _, err := r.Describe(ctx, name); err != nil {
					continue
				}
				b, _ := json.Marshal(map[string]string{"method": name})
				if err := sink.Send(sse.Event{Event: "changed", Data: string(b)}); err != nil {
					return err
				}
			}
		}
	}, sse.WithWriteTimeout(30*time.Second)).ServeHTTP(w, q)
}
