# Server-Sent Events (pkg/transport/sse)

`pkg/transport/sse` wraps the common pitfalls of SSE (server push) in Go: it sets streaming response headers automatically,
avoids write-timeout cutoffs, flushes each event (piercing otelhttp / compress wrapper chains), and ends cleanly when the client disconnects.

## Quick Start

```go
import "github.com/rushteam/beauty/pkg/transport/sse"

mux := http.NewServeMux()
mux.Handle("/events", sse.Handler(func(r *http.Request, sink sse.Sink) error {
    topic  := r.URL.Query().Get("topic")     // read query as usual
    lastID := r.Header.Get("Last-Event-ID")  // reconnect: resume from this point
    ctx := r.Context()
    for {
        select {
        case <-ctx.Done():                    // client disconnect → exit
            return ctx.Err()
        case ev := <-subscribe(topic, lastID):
            if err := sink.Send(sse.Event{ID: ev.ID, Event: "msg", Data: ev.Data}); err != nil {
                return err                     // write failed (connection gone) → stop
            }
        }
    }
}))

app := beauty.New(beauty.WithService(webserver.New(":8080", mux)))
```

## Event

```go
type Event struct {
    ID    string // optional; client sends Last-Event-ID on reconnect for resume
    Event string // optional; client addEventListener(type) subscription
    Data  string // payload; newlines are split into multiple data: lines
    Retry int    // optional; client reconnect wait (ms, sent only when >0)
}
```

`Sink` interface (concurrency-safe; callable from multiple goroutines):

- `Send(Event) error` — send one event and flush immediately.
- `Comment(text string) error` — send a comment line (`: text`); ignored by clients; useful for keepalive heartbeats.

## Options

| Option | Description |
|------|------|
| `WithWriteTimeout(d)` | Deadline per event write; default `DefaultWriteTimeout` (30s). This is a **per-write** timeout (reset for each event), not a long-connection cutoff; slow/dead clients that block a single write will error out and exit, avoiding stuck goroutines. Pass `0` to disable (use with caution). |

## Returning HTTP errors before the first write

The default handler flushes HTTP 200 before invoking the callback. When initialization
can fail, use `WithLazyStart()` to defer headers until the first `Send` or `Comment`.
A heartbeat counts as the first write.

```go
mux.Handle("/events", sse.Stream(subscribe,
    sse.WithLazyStart(),
    sse.WithBeforeStartErrorHandler(func(w http.ResponseWriter, r *http.Request, err error) {
        http.Error(w, "subscription unavailable", http.StatusServiceUnavailable)
    }),
    sse.WithStreamErrorHandler(func(r *http.Request, sink sse.Sink, err error) {
        _ = sink.Send(sse.Event{Event: "error", Data: "stream interrupted"})
    }),
))
```

- Before the first write, an error produces HTTP 500 without exposing the original error.
  Use `WithBeforeStartErrorHandler` to customize the response. An empty successful stream
  returns HTTP 200 with SSE headers.
- After the first write the status is fixed. The default error comment contains the original
  error text. Use `WithStreamErrorHandler` to send a public message. Cancellation skips both handlers.
- Lazy mode clears the write deadline while waiting for the first write. Set a timeout for
  upstream initialization. Per-write deadlines resume on the first write. Join concurrent
  senders before the callback returns.

## Behavior Details

- Automatically sets `Content-Type: text/event-stream`, `Cache-Control: no-cache`,
  `X-Accel-Buffering: no` (hint nginx and similar proxies not to buffer).
- Single-line fields like `id` / `event` / comments are sanitized for newlines to prevent frame injection.
- Event formatting uses `sync.Pool` to reuse buffers and reduce allocations under high-frequency push.

## Working with Middleware / Server

- **Write timeout**: webserver does not set `WriteTimeout` by default (long-connection friendly); even if you set one via
  `webserver.WithWriteTimeout`, this package's rolling write timeout keeps streaming on a single connection alive.
- **compress**: can be stacked; gzip flushes per event (client must send `Accept-Encoding: gzip`);
  SSE routes usually do not need compression.
- **timeout middleware**: do not wrap SSE routes — `http.TimeoutHandler` buffers the entire response.
