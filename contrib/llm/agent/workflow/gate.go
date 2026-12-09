package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

var (
	// ErrRejected 表示人工关口被驳回。配合 WithReworkTo 可把驳回意见作为失败反馈打回上游。
	ErrRejected = errors.New("workflow: rejected at gate")
	// ErrAnswerRequired 表示检查点停在人工关口,Resume 时必须用 WithAnswer 提供答复。
	ErrAnswerRequired = errors.New("workflow: checkpoint awaits an answer")
)

// Answer 是人工关口的答复。
type Answer struct {
	Approved bool            `json:"approved"`
	Comment  string          `json:"comment,omitempty"`
	Data     json.RawMessage `json:"data,omitempty"` // 补充输入(如修改后的参数)
}

// Interrupt 描述工作流停在哪个节点、等待什么答复。
type Interrupt struct {
	Node   NodeID          `json:"node"`
	Path   []NodeID        `json:"path,omitempty"` // 嵌套子工作流时从外到内的节点路径;直接 Await 时为空
	Prompt string          `json:"prompt"`
	Data   json.RawMessage `json:"data,omitempty"` // 给审批人看的材料
}

func (it Interrupt) path() []NodeID {
	if len(it.Path) > 0 {
		return it.Path
	}
	return []NodeID{it.Node}
}

// InterruptError 由 Await 返回,节点把它原样返回即可让工作流暂停。
// 引擎暂停时填入 Checkpoint;持久化它,拿到答复后交给 Engine.Resume(WithAnswer)。
type InterruptError struct {
	Interrupt  Interrupt
	Checkpoint *Checkpoint
}

func (e *InterruptError) Error() string {
	return fmt.Sprintf("workflow: node %q awaits answer: %s", e.Interrupt.Node, e.Interrupt.Prompt)
}

type nodeKey struct{}

func withNode(ctx context.Context, id NodeID) context.Context {
	return context.WithValue(ctx, nodeKey{}, id)
}

// Await 在节点内请求人工答复。首次执行时返回 *InterruptError,节点应原样返回该错误,
// 工作流随即暂停;Resume(WithAnswer) 后同一节点重新执行,此时 Await 直接返回答复。
// 因此 Await 之前的逻辑会执行两次,应保持幂等(或把副作用放在 Await 之后)。
// 节点结束(成功或失败)后答复即被消费,返工再次进入该节点会重新请求。
func Await(ctx context.Context, state *State, prompt string, data any) (Answer, error) {
	id, _ := ctx.Value(nodeKey{}).(NodeID)
	if id == "" {
		return Answer{}, errors.New("workflow: Await must be called inside a running node")
	}
	if ans, ok := state.answer(id); ok {
		return ans, nil
	}
	var raw json.RawMessage
	if data != nil {
		b, err := json.Marshal(data)
		if err != nil {
			return Answer{}, fmt.Errorf("workflow: await data: %w", err)
		}
		raw = b
	}
	return Answer{}, &InterruptError{Interrupt: Interrupt{Node: id, Prompt: prompt, Data: raw}}
}

// ApprovalNode 创建一个人工审批关口:批准时返回路由键 "approved";
// 驳回时返回包装了 ErrRejected 的错误(附审批意见),配合 WithReworkTo 打回上游返工,
// 上游节点用 State.LastFailure 读到驳回意见。material 从 State 中取出给审批人看的材料,可为 nil。
func ApprovalNode(prompt string, material func(*State) any) NodeFunc {
	return func(ctx context.Context, state *State) (string, error) {
		var data any
		if material != nil {
			data = material(state)
		}
		ans, err := Await(ctx, state, prompt, data)
		if err != nil {
			return "", err
		}
		if !ans.Approved {
			if ans.Comment == "" {
				return "", ErrRejected
			}
			return "", fmt.Errorf("%w: %s", ErrRejected, ans.Comment)
		}
		return "approved", nil
	}
}

func (s *State) answer(node NodeID) (Answer, bool) {
	s.ansMu.RLock()
	defer s.ansMu.RUnlock()
	a, ok := s.answers[node]
	return a, ok
}

func (s *State) setAnswer(node NodeID, a Answer) {
	s.ansMu.Lock()
	defer s.ansMu.Unlock()
	if s.answers == nil {
		s.answers = make(map[NodeID]Answer)
	}
	s.answers[node] = a
}

func (s *State) clearAnswer(node NodeID) {
	s.ansMu.Lock()
	defer s.ansMu.Unlock()
	delete(s.answers, node)
}

// ResumeOption 配置 Resume。
type ResumeOption func(*resumeConfig)

type resumeConfig struct {
	answer *Answer
}

// WithAnswer 提供人工关口的答复;检查点停在关口时必须提供。
func WithAnswer(a Answer) ResumeOption {
	return func(c *resumeConfig) { c.answer = &a }
}
