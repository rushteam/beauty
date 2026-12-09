package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
)

// GateToolName 是工作流人工关口映射成 agent.Requirement 时使用的 ToolCall.Name。
const GateToolName = "workflow_gate"

// GateRequest 是关口 Requirement 中 ToolCall.Arguments 的内容,供审批界面展示。
type GateRequest struct {
	Node   NodeID          `json:"node"`
	Path   []NodeID        `json:"path,omitempty"`
	Prompt string          `json:"prompt"`
	Data   json.RawMessage `json:"data,omitempty"`
}

// AsAgent 把工作流包装成 agent.Agent,可作为 Team/Chain 成员、AgentAsTool、httpui 等的后端:
//   - Run 执行工作流,agent.WithModel / agent.WithSystem 写入 State 的 "model" / "system",其余选项忽略;
//   - 人工关口暂停时产出 EventPaused,Requirements 只有一项(ToolCall.Name 为 GateToolName,
//     Arguments 为 GateRequest JSON);
//   - Continue 用对应 Resolution 的 Approved / Reason / Data 作为 Answer 的 Approved / Comment / Data 恢复执行。
//
// Continue 按 runID 读取检查点:Engine 配置了 WithCheckpointStore 时用它(可跨进程恢复),
// 否则使用适配器自带的内存存储(仅限本进程)。
func (e *Engine) AsAgent(name, description string) agent.Agent {
	eng := e
	if e.store == nil {
		cp := *e
		cp.store = NewMemoryCheckpointStore()
		eng = &cp
	}
	return &workflowAgent{eng: eng, info: agent.Info{Name: name, Description: description}}
}

type workflowAgent struct {
	eng  *Engine
	info agent.Info
}

func (a *workflowAgent) Info() agent.Info { return a.info }

func (a *workflowAgent) Run(ctx context.Context, req llm.Request, opts ...agent.Option) iter.Seq2[agent.Event, error] {
	if m, ok := agent.GetOption[agent.WithModel](opts); ok {
		req.Model = string(m)
	}
	if s, ok := agent.GetOption[agent.WithSystem](opts); ok {
		req.System = string(s)
	}
	return a.adapt(a.eng.RunIter(ctx, req))
}

func (a *workflowAgent) Continue(ctx context.Context, runID string, resolutions []agent.Resolution, _ ...agent.Option) iter.Seq2[agent.Event, error] {
	return func(yield func(agent.Event, error) bool) {
		fail := func(err error) {
			yield(agent.Event{Type: agent.EventError, RunID: runID, AgentName: a.info.Name, Err: err}, err)
		}
		cp, err := a.eng.store.LatestCheckpoint(ctx, runID)
		if err != nil {
			fail(fmt.Errorf("workflow: load checkpoint of run %q: %w", runID, err))
			return
		}
		if cp.Interrupt == nil {
			fail(fmt.Errorf("workflow: run %q is not awaiting an answer", runID))
			return
		}
		id := gateID(cp)
		var res *agent.Resolution
		for i := range resolutions {
			if resolutions[i].ID == id {
				res = &resolutions[i]
			}
		}
		if res == nil {
			fail(fmt.Errorf("workflow: missing resolution for %q", id))
			return
		}
		ans := Answer{Approved: res.Approved, Comment: res.Reason, Data: res.Data}
		for ev, err := range a.adapt(a.eng.ResumeIter(ctx, cp, WithAnswer(ans))) {
			if !yield(ev, err) {
				return
			}
		}
	}
}

// adapt 把引擎事件转成 agent 约定:错误产出 EventError,关口暂停产出带 Requirements 的 EventPaused。
func (a *workflowAgent) adapt(seq iter.Seq2[agent.Event, error]) iter.Seq2[agent.Event, error] {
	return func(yield func(agent.Event, error) bool) {
		for ev, err := range seq {
			if err != nil {
				yield(agent.Event{Type: agent.EventError, RunID: ev.RunID, AgentName: a.info.Name, Err: err}, err)
				return
			}
			switch ev.Type {
			case agent.EventPaused:
				ie, ok := errors.AsType[*InterruptError](ev.Err)
				if !ok || ie.Checkpoint == nil {
					err := fmt.Errorf("workflow: paused without checkpoint")
					yield(agent.Event{Type: agent.EventError, RunID: ev.RunID, AgentName: a.info.Name, Err: err}, err)
					return
				}
				yield(agent.Event{
					Type:         agent.EventPaused,
					Step:         ev.Step,
					RunID:        ev.RunID,
					AgentName:    a.info.Name,
					Result:       ie.Interrupt.Prompt,
					Requirements: []agent.Requirement{gateRequirement(a.eng.workflow.ID, ie.Checkpoint)},
				}, nil)
				return
			case agent.EventFinal:
				ev.AgentName = a.info.Name
			default:
				if ev.AgentName != "" {
					ev.AgentName = a.info.Name + "/" + ev.AgentName
				}
			}
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func gateID(cp *Checkpoint) string {
	return fmt.Sprintf("gate:%s:%d", cp.Interrupt.Node, cp.StepCount)
}

func gateRequirement(workflowID string, cp *Checkpoint) agent.Requirement {
	it := cp.Interrupt
	args, _ := json.Marshal(GateRequest{Node: it.Node, Path: it.Path, Prompt: it.Prompt, Data: it.Data})
	id := gateID(cp)
	return agent.Requirement{
		ID:       id,
		ToolCall: llm.ToolCall{ID: id, Name: GateToolName, Arguments: args},
		Source:   "workflow:" + workflowID,
	}
}

// SubworkflowNode 把另一个工作流嵌为节点:子流程读取父 State 的消息与 "model" / "system",
// 完成后把输出追加为 assistant 消息并 SetOutput。
//
// 子流程停在人工关口时,父流程在本节点暂停,Interrupt 沿用子关口的 Prompt / Data,
// Path 记录从外到内的节点路径;子流程的检查点存在父 State 中,随父检查点一起持久化,
// 父流程 Resume(WithAnswer) 时把答复交给子流程继续。子流程的 runID 为 "<父 runID>.<节点 ID>"。
func SubworkflowNode(sub *Engine) NodeFunc {
	return func(ctx context.Context, state *State) (string, error) {
		node, _ := ctx.Value(nodeKey{}).(NodeID)
		key := subCheckpointKey(node)
		var (
			out *llm.Response
			err error
		)
		if cp, ok := GetTyped[*Checkpoint](state, key); ok && cp != nil {
			ans, ok := state.answer(node)
			if !ok {
				return "", fmt.Errorf("workflow: subworkflow %q resumed without answer", node)
			}
			out, err = sub.Resume(ctx, cp, WithAnswer(ans))
		} else {
			model, _ := GetTyped[string](state, "model")
			system, _ := GetTyped[string](state, "system")
			parent, _ := ctx.Value(runKey{}).(string)
			req := llm.Request{Model: model, System: system, Messages: state.Messages()}
			out, err = sub.Run(ctx, req, WithRunID(parent+"."+string(node)))
		}
		if ie, ok := errors.AsType[*InterruptError](err); ok {
			state.Set(key, ie.Checkpoint)
			path := append([]NodeID{node}, ie.Interrupt.path()...)
			return "", &InterruptError{Interrupt: Interrupt{Node: node, Path: path, Prompt: ie.Interrupt.Prompt, Data: ie.Interrupt.Data}}
		}
		state.del(key)
		if err != nil {
			return "", err
		}
		if out != nil {
			state.AppendMessage(llm.Message{Role: llm.Assistant, Content: out.Content, Source: llm.SourceModel})
			state.SetOutput(out)
		}
		return "", nil
	}
}

func subCheckpointKey(node NodeID) string { return "__workflow.subcheckpoint." + string(node) }

type runKey struct{}
