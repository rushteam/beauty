package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sync"

	"github.com/rushteam/beauty/contrib/llm"
)

// ApprovalRule 是一条持久化的审批规则。
// 当工具名匹配且(Arguments 为 nil 或精确匹配时)自动放行,无需再次审批。
type ApprovalRule struct {
	ToolName  string            `json:"tool_name"`
	Arguments map[string]string `json:"arguments,omitempty"`
}

// matches 检查规则是否匹配给定的工具调用。
func (r ApprovalRule) matches(tc llm.ToolCall) bool {
	if r.ToolName != tc.Name {
		return false
	}
	if r.Arguments == nil {
		return true
	}
	var args map[string]string
	if len(tc.Arguments) > 0 && json.Unmarshal(tc.Arguments, &args) != nil {
		return false
	}
	if len(args) != len(r.Arguments) {
		return false
	}
	for k, v := range r.Arguments {
		if got, ok := args[k]; !ok || got != v {
			return false
		}
	}
	return true
}

// ApprovalStore 管理 standing approval rules,支持并发访问。
// 可挂到 Runner 上,askRequirements 检查前先过 standing rules。
type ApprovalStore struct {
	mu    sync.RWMutex
	rules []ApprovalRule
}

// NewApprovalStore 创建空的审批规则存储。
func NewApprovalStore() *ApprovalStore {
	return &ApprovalStore{}
}

// Add 添加一条 standing rule(后续同名工具自动放行)。
func (s *ApprovalStore) Add(rule ApprovalRule) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.rules {
		if r.ToolName == rule.ToolName && jsonEqual(r.Arguments, rule.Arguments) {
			return
		}
	}
	s.rules = append(s.rules, ApprovalRule{ToolName: rule.ToolName, Arguments: maps.Clone(rule.Arguments)})
}

// IsApproved 检查给定工具调用是否匹配任何 standing rule。
func (s *ApprovalStore) IsApproved(tc llm.ToolCall) bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, r := range s.rules {
		if r.matches(tc) {
			return true
		}
	}
	return false
}

// Rules 返回当前所有规则的快照。
func (s *ApprovalStore) Rules() []ApprovalRule {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ApprovalRule, len(s.rules))
	for i, rule := range s.rules {
		out[i] = ApprovalRule{ToolName: rule.ToolName, Arguments: maps.Clone(rule.Arguments)}
	}
	return out
}

// Clear 清除所有 standing rules。
func (s *ApprovalStore) Clear() {
	s.mu.Lock()
	s.rules = nil
	s.mu.Unlock()
}

// MarshalJSON 序列化(用于 session 持久化)。
func (s *ApprovalStore) MarshalJSON() ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return json.Marshal(s.rules)
}

// UnmarshalJSON 反序列化(用于 session 恢复)。
func (s *ApprovalStore) UnmarshalJSON(data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return json.Unmarshal(data, &s.rules)
}

func jsonEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return maps.Equal(a, b)
}

type approvalSessionKey struct{}

// WithApprovalSession 为 Run 和 Continue 标识当前会话。id 由调用方提供且应在不同会话间唯一。
func WithApprovalSession(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, approvalSessionKey{}, id)
}

func (r *Runner) approvalSession(ctx context.Context) string {
	if id, ok := ctx.Value(approvalSessionKey{}).(string); ok {
		return id
	}
	return r.SessionID
}

type sessionGrant struct {
	session   string
	tool      string
	arguments json.RawMessage
	prefix    []string
}

type sessionApprovalStore struct {
	mu     sync.RWMutex
	grants map[string][]sessionGrant
}

func (s *sessionApprovalStore) add(grant *sessionGrant) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.grants == nil {
		s.grants = make(map[string][]sessionGrant)
	}
	for _, existing := range s.grants[grant.session] {
		if existing.tool == grant.tool && sameArguments(existing.arguments, grant.arguments) && slices.Equal(existing.prefix, grant.prefix) {
			return
		}
	}
	s.grants[grant.session] = append(s.grants[grant.session], *grant)
}

// ClearSessionApprovals 清除指定会话当前已记录的授权。
func (r *Runner) ClearSessionApprovals(id string) {
	r.sessionApprovals.mu.Lock()
	defer r.sessionApprovals.mu.Unlock()
	delete(r.sessionApprovals.grants, id)
}

func (r *Runner) approved(ctx context.Context, t Tool, tc llm.ToolCall) bool {
	if t.ApprovalPreview != nil {
		return false
	}
	if r.ApprovalRules.IsApproved(tc) {
		return true
	}
	id := r.approvalSession(ctx)
	if id == "" {
		return false
	}
	r.sessionApprovals.mu.RLock()
	grants := r.sessionApprovals.grants[id]
	r.sessionApprovals.mu.RUnlock()
	for _, grant := range grants {
		if grant.tool != tc.Name {
			continue
		}
		if len(grant.prefix) == 0 && sameArguments(grant.arguments, tc.Arguments) {
			return true
		}
		if len(grant.prefix) > 0 && t.MatchApprovalPrefix != nil && t.MatchApprovalPrefix(tc.Arguments, grant.prefix) {
			return true
		}
	}
	return false
}

func (r *Runner) newSessionGrant(ctx context.Context, t Tool, tc llm.ToolCall, res Resolution) (*sessionGrant, error) {
	id := r.approvalSession(ctx)
	if !res.ForSession || id == "" {
		return nil, errors.New("agent: session approval requires ForSession and an explicit session ID")
	}
	if t.ApprovalPreview != nil {
		return nil, errors.New("agent: tools with an approval preview require individual approval")
	}
	grant := &sessionGrant{session: id, tool: tc.Name}
	if len(res.CommandPrefix) == 0 {
		grant.arguments = bytes.Clone(tc.Arguments)
	} else {
		if t.MatchApprovalPrefix == nil || !t.MatchApprovalPrefix(tc.Arguments, res.CommandPrefix) {
			return nil, errors.New("agent: command prefix does not match the approved call")
		}
		grant.prefix = slices.Clone(res.CommandPrefix)
	}
	return grant, nil
}

func sameArguments(a, b json.RawMessage) bool {
	if bytes.Equal(a, b) {
		return true
	}
	var compactA, compactB bytes.Buffer
	return json.Compact(&compactA, a) == nil && json.Compact(&compactB, b) == nil &&
		bytes.Equal(compactA.Bytes(), compactB.Bytes())
}
