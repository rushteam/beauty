package httpui

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/rushteam/beauty/contrib/llm/agent/checkpoint"
)

const (
	defaultPageSize = 100
	maxPageSize     = 500
	pollEvery       = 200 * time.Millisecond
	heartbeatEvery  = 15 * time.Second
)

func (h *Handler) serveEventPage(w http.ResponseWriter, r *http.Request) {
	_, _, page, ok := h.readEventPage(w, r, false)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(page)
}

func (h *Handler) readEventPage(w http.ResponseWriter, r *http.Request, sse bool) (checkpoint.EventLog, string, checkpoint.EventPage, bool) {
	query := r.URL.Query()
	runID := query.Get("run_id")
	if runID == "" {
		http.Error(w, "run_id query required", http.StatusBadRequest)
		return nil, "", checkpoint.EventPage{}, false
	}
	log, ok := h.Store.(checkpoint.EventLog)
	if !ok {
		http.Error(w, "checkpoint event log unavailable", http.StatusNotImplemented)
		return nil, "", checkpoint.EventPage{}, false
	}
	cursor := query.Get("after")
	if sse && r.Header.Get("Last-Event-ID") != "" {
		cursor = r.Header.Get("Last-Event-ID")
	}
	after, err := parseInt(cursor, 0)
	if err != nil || after < 0 {
		http.Error(w, "invalid event cursor", http.StatusBadRequest)
		return nil, "", checkpoint.EventPage{}, false
	}
	limit, err := parseInt(query.Get("limit"), defaultPageSize)
	if err != nil || limit < 1 || limit > maxPageSize {
		http.Error(w, "invalid event page size", http.StatusBadRequest)
		return nil, "", checkpoint.EventPage{}, false
	}
	page, err := checkpoint.ReadEventPage(r.Context(), log, runID, after, limit)
	if errors.Is(err, checkpoint.ErrEventCursor) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return nil, "", checkpoint.EventPage{}, false
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return nil, "", checkpoint.EventPage{}, false
	}
	if page.Tail == "" && len(page.Events) == 0 && page.Cursor == 0 {
		http.Error(w, "run events not found", http.StatusNotFound)
		return nil, "", checkpoint.EventPage{}, false
	}
	return log, runID, page, true
}

func parseInt(raw string, fallback int) (int, error) {
	if raw == "" {
		return fallback, nil
	}
	return strconv.Atoi(raw)
}

func (h *Handler) serveReplay(w http.ResponseWriter, r *http.Request) {
	follow := false
	if raw := r.URL.Query().Get("follow"); raw != "" {
		var err error
		follow, err = strconv.ParseBool(raw)
		if err != nil {
			http.Error(w, "invalid follow value", http.StatusBadRequest)
			return
		}
	}
	log, runID, page, ok := h.readEventPage(w, r, true)
	if !ok {
		return
	}
	if follow && len(page.Events) == 0 && terminalEvent(page.Tail) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if _, err := prepareSSE(w); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	controller := http.NewResponseController(w)
	if err := controller.Flush(); err != nil {
		return
	}

	ctx := r.Context()
	singlePage := !follow && r.URL.Query().Has("limit")
	poll := time.NewTicker(pollEvery)
	defer poll.Stop()
	heartbeat := time.NewTicker(heartbeatEvery)
	defer heartbeat.Stop()
	for {
		for _, ev := range page.Events {
			if err := checkpoint.WriteSSE(w, ev); err != nil {
				return
			}
			if err := controller.Flush(); err != nil {
				return
			}
		}
		if singlePage {
			return
		}
		if !page.HasMore {
			if !follow || terminalEvent(page.Tail) {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-heartbeat.C:
				if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
					return
				}
				if err := controller.Flush(); err != nil {
					return
				}
			case <-poll.C:
			}
		}
		next, err := checkpoint.ReadEventPage(ctx, log, runID, page.Cursor, defaultPageSize)
		if err != nil || (next.Tail == "" && len(next.Events) == 0) {
			return
		}
		page = next
	}
}

func terminalEvent(typ checkpoint.Type) bool {
	return typ == checkpoint.TypeRunCompleted || typ == checkpoint.TypeRunError
}
