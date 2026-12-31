// Package control 提供显式注册、按主体授权的结构化控制接口。调用方负责认证，
// 通过 authz.ContextWithSubject 传递可信身份。不会自动导出 Console 命令。
package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"reflect"
	"regexp"
	"sort"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rushteam/beauty/pkg/api/audit"
	"github.com/rushteam/beauty/pkg/api/authz"
	"github.com/rushteam/beauty/pkg/messaging/stream"
)

const (
	Read     = "control.read"
	Write    = "control.write"
	Watch    = "control.watch"
	MaxInput = 1 << 20
)

var (
	ErrDenied  = errors.New("control: access denied")
	ErrInvalid = errors.New("control: invalid input")
	ErrFailed  = errors.New("control: call failed")
	validName  = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_.-]{0,127}$`)
)

// Method 的 schema 用于发现。字段约束和对象级权限由处理函数检查。
type Method struct {
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	ReadOnly     bool            `json:"read_only"`
	InputSchema  json.RawMessage `json:"input_schema,omitempty"`
	OutputSchema json.RawMessage `json:"output_schema,omitempty"`
}

func (m Method) clone() Method {
	m.InputSchema = bytes.Clone(m.InputSchema)
	m.OutputSchema = bytes.Clone(m.OutputSchema)
	return m
}
func (m Method) permission() string {
	if m.ReadOnly {
		return Read
	}
	return Write
}

type Handler func(context.Context, json.RawMessage) (any, error)
type entry struct {
	Method
	handle Handler
}
type Registry struct {
	mu      sync.RWMutex
	methods map[string]entry
	auth    authz.Enforcer
	sink    audit.Sink
	changes *stream.Broadcaster[string]
}

// New 缺少授权器或审计出口时拒绝访问。
func New(auth authz.Enforcer, sink audit.Sink) *Registry {
	if missing(auth) {
		auth = nil
	}
	if missing(sink) {
		sink = nil
	}
	return &Registry{auth: auth, sink: sink, methods: make(map[string]entry), changes: stream.New[string]()}
}

// 接口可包含 nil 指针或 nil 函数，尤其是 audit.SinkFunc。
func missing(v any) bool {
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Pointer, reflect.Func, reflect.Map, reflect.Slice, reflect.Chan, reflect.Interface:
		return rv.IsNil()
	default:
		return false
	}
}

func object(b []byte) bool {
	return len(b) > 0 && bytes.HasPrefix(bytes.TrimLeft(b, " \n\t\r"), []byte("{")) && utf8.Valid(b) && json.Valid(b)
}

func (r *Registry) Register(m Method, h Handler) error {
	if !validName.MatchString(m.Name) || h == nil || m.InputSchema != nil && !object(m.InputSchema) || m.OutputSchema != nil && !object(m.OutputSchema) {
		return ErrInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.methods[m.Name]; ok {
		return errors.New("control: duplicate method " + m.Name)
	}
	r.methods[m.Name] = entry{m.clone(), h}
	return nil
}

// Register 将 JSON 对象严格解码成 T，拒绝未知字段。
func Register[T any](r *Registry, m Method, h func(context.Context, T) (any, error)) error {
	if h == nil {
		return ErrInvalid
	}
	return r.Register(m, func(ctx context.Context, in json.RawMessage) (any, error) {
		var v T
		dec := json.NewDecoder(bytes.NewReader(in))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&v); err != nil {
			return nil, ErrInvalid
		}
		return h(ctx, v)
	})
}

func (r *Registry) allowed(ctx context.Context, action, name string) (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
			slog.Warn("control authorization failed")
		}
	}()
	s, ok := authz.SubjectFromContext(ctx)
	return ok && s.ID != "" && r.auth != nil && r.sink != nil && r.auth.Authorize(ctx, s, action, name) == nil
}
func (r *Registry) lookup(name string) (entry, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.methods[name]
	return e, ok
}

func (r *Registry) List(ctx context.Context) []Method {
	r.mu.RLock()
	entries := make([]Method, 0, len(r.methods))
	for _, e := range r.methods {
		entries = append(entries, e.Method)
	}
	r.mu.RUnlock()
	out := make([]Method, 0, len(entries))
	for _, m := range entries {
		if r.allowed(ctx, m.permission(), m.Name) {
			out = append(out, m.clone())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
func (r *Registry) Describe(ctx context.Context, name string) (Method, error) {
	e, ok := r.lookup(name)
	if !ok || !r.allowed(ctx, e.permission(), name) {
		return Method{}, ErrDenied
	}
	return e.clone(), nil
}

func status(err error) int {
	switch err {
	case nil:
		return http.StatusOK
	case ErrInvalid:
		return http.StatusBadRequest
	case ErrDenied:
		return http.StatusForbidden
	default:
		return http.StatusInternalServerError
	}
}

func (r *Registry) record(ctx context.Context, op, name string, read bool, err error) {
	if r.sink == nil {
		return
	}
	// 审计在操作完成后执行，出口故障不能让已成功的写入被误当成失败重试。
	defer func() {
		if recover() != nil {
			slog.Warn("control audit write failed")
		}
	}()
	if !validName.MatchString(name) {
		name = ""
	}
	s, _ := authz.SubjectFromContext(ctx)
	a := audit.ActionUpdate
	if read {
		a = audit.ActionRead
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if r.sink.Write(ctx, audit.Entry{UserID: s.ID, Method: op, Time: time.Now(), ResourceID: name, Action: a, Status: status(err)}) != nil {
		slog.Warn("control audit write failed")
	}
}

// Call 只返回公开错误。审计不包含参数、结果或内部错误。
func (r *Registry) Call(ctx context.Context, name string, in json.RawMessage) (out json.RawMessage, err error) {
	e, ok := r.lookup(name)
	defer func() {
		if recover() != nil {
			out, err = nil, ErrFailed
		}
		r.record(ctx, "call", name, e.ReadOnly, err)
	}()
	if ctx.Err() != nil {
		return nil, ErrFailed
	}
	if !ok || !r.allowed(ctx, e.permission(), name) {
		return nil, ErrDenied
	}
	if len(in) > MaxInput || !object(in) {
		return nil, ErrInvalid
	}
	if ctx.Err() != nil {
		return nil, ErrFailed
	}
	v, err := e.handle(ctx, in)
	if err != nil {
		if errors.Is(err, ErrInvalid) {
			return nil, ErrInvalid
		}
		if errors.Is(err, ErrDenied) {
			return nil, ErrDenied
		}
		return nil, ErrFailed
	}
	out, err = json.Marshal(v)
	if err != nil {
		return nil, ErrFailed
	}
	return out, nil
}

// Changed 通知订阅者重新读取快照，不传递调用参数或结果。
func (r *Registry) Changed(name string) {
	if _, ok := r.lookup(name); ok {
		r.changes.Publish(name)
	}
}
