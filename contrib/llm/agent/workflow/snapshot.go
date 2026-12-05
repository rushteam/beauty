package workflow

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"

	"github.com/rushteam/beauty/contrib/llm"
)

// Snapshot 返回 State 的独立副本:消息、输出、失败记录与答复各自拷贝,
// values 为浅拷贝——指针/map/slice 类型的值仍与原 State 共享,
// 需要快照语义的值应存不可变值,或修改时整体替换(Set 新值)而不是原地改。
func (s *State) Snapshot() *State {
	c := NewState()
	s.valMu.RLock()
	maps.Copy(c.values, s.values)
	s.valMu.RUnlock()

	s.msgMu.RLock()
	c.msgs = append([]llm.Message(nil), s.msgs...)
	s.msgMu.RUnlock()

	s.outMu.RLock()
	if s.output != nil {
		out := *s.output
		c.output = &out
	}
	s.outMu.RUnlock()

	s.failMu.RLock()
	if s.failure != nil {
		f := *s.failure
		c.failure = &f
	}
	s.failMu.RUnlock()

	s.ansMu.RLock()
	if len(s.answers) > 0 {
		c.answers = maps.Clone(s.answers)
	}
	s.ansMu.RUnlock()
	return c
}

type stateJSON struct {
	Values   map[string]json.RawMessage `json:"values,omitempty"`
	Messages []messageJSON              `json:"messages,omitempty"`
	Output   *llm.Response              `json:"output,omitempty"`
	Failure  *failureJSON               `json:"failure,omitempty"`
	Answers  map[NodeID]Answer          `json:"answers,omitempty"`
}

// messageJSON 补上 llm.Message 中 json:"-" 的 Source,恢复后消息来源不丢失。
type messageJSON struct {
	llm.Message
	Source llm.SourceType `json:"source,omitempty"`
}

type failureJSON struct {
	Node  NodeID `json:"node"`
	Error string `json:"error"`
	Visit int    `json:"visit"`
}

// MarshalJSON 把 State 编码为 JSON,用于把 Checkpoint 持久化到数据库/Redis 后跨进程 Resume。
// values 中不能 JSON 编码的值(func、chan 等)会返回错误。
func (s *State) MarshalJSON() ([]byte, error) {
	snap := s.Snapshot()
	out := stateJSON{Output: snap.output, Answers: snap.answers}
	if len(snap.values) > 0 {
		out.Values = make(map[string]json.RawMessage, len(snap.values))
		for k, v := range snap.values {
			raw, err := json.Marshal(v)
			if err != nil {
				return nil, fmt.Errorf("workflow: state value %q: %w", k, err)
			}
			out.Values[k] = raw
		}
	}
	for _, m := range snap.msgs {
		out.Messages = append(out.Messages, messageJSON{Message: m, Source: m.Source})
	}
	if f := snap.failure; f != nil {
		fj := &failureJSON{Node: f.Node, Visit: f.Visit}
		if f.Err != nil {
			fj.Error = f.Err.Error()
		}
		out.Failure = fj
	}
	return json.Marshal(out)
}

// UnmarshalJSON 从 MarshalJSON 的输出恢复 State。values 以 json.RawMessage 保存,
// 首次 GetTyped[T] 时解码为 T 并缓存;Get 拿到的是 json.RawMessage。
// 失败记录的 Err 恢复为只含原错误文本的 error(errors.Is 对原哨兵错误不再成立)。
func (s *State) UnmarshalJSON(data []byte) error {
	var in stateJSON
	if err := json.Unmarshal(data, &in); err != nil {
		return err
	}
	s.valMu.Lock()
	s.values = make(map[string]any, len(in.Values))
	for k, v := range in.Values {
		s.values[k] = v
	}
	s.valMu.Unlock()

	s.msgMu.Lock()
	s.msgs = make([]llm.Message, 0, len(in.Messages))
	for _, m := range in.Messages {
		msg := m.Message
		msg.Source = m.Source
		s.msgs = append(s.msgs, msg)
	}
	s.msgVer.Add(1)
	s.msgMu.Unlock()

	s.outMu.Lock()
	s.output = in.Output
	s.outMu.Unlock()

	s.failMu.Lock()
	s.failure = nil
	if f := in.Failure; f != nil {
		s.failure = &Failure{Node: f.Node, Err: errors.New(f.Error), Visit: f.Visit}
	}
	s.failMu.Unlock()

	s.ansMu.Lock()
	s.answers = in.Answers
	s.ansMu.Unlock()
	return nil
}
