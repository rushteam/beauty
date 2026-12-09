package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

var (
	// ErrVisitLimit 表示节点被执行的轮数超过 FailurePolicy.MaxVisits(返工或循环失控)。
	ErrVisitLimit = errors.New("workflow: node visit limit exceeded")
	// ErrDefinitionChanged 表示 Checkpoint 记录的图定义指纹与当前 Workflow 不一致。
	ErrDefinitionChanged = errors.New("workflow: definition changed since checkpoint")
)

// FailurePolicy 决定节点返回错误后的走向。零值:不重试、不返工,错误直接终止工作流。
//
// 返工(ReworkTo)用于"评审不通过打回实现"这类受控回路:失败节点把错误记入 State
// (见 State.LastFailure),流程跳到 ReworkTo 节点重新执行,下游照常推进。
// 与用条件边构造环相比,返工把"失败后回到哪里"声明在节点上,配合 MaxVisits 防止无限打回。
type FailurePolicy struct {
	// Retries 为原地重试次数(不含首次)。重试不计入 MaxVisits。
	Retries int
	// Backoff 为每次重试前的等待时间。
	Backoff time.Duration
	// RetryIf 判断错误是否值得重试;nil 表示都重试。ctx 取消不会重试。
	RetryIf func(error) bool
	// ReworkTo 为重试耗尽后打回的节点;为空则工作流以该错误终止。
	ReworkTo NodeID
	// MaxVisits 为节点最多被执行的轮数(含首轮,返工与循环都计入);0 不限制。
	MaxVisits int
}

// NodeOption 配置节点。
type NodeOption func(*Node)

// WithRetry 设置原地重试次数与每次重试前的等待时间。
func WithRetry(n int, backoff time.Duration) NodeOption {
	return func(nd *Node) { nd.Policy.Retries, nd.Policy.Backoff = n, backoff }
}

// WithRetryIf 只重试 fn 返回 true 的错误。
func WithRetryIf(fn func(error) bool) NodeOption {
	return func(nd *Node) { nd.Policy.RetryIf = fn }
}

// WithReworkTo 设置重试耗尽后打回的节点。
func WithReworkTo(target NodeID) NodeOption {
	return func(nd *Node) { nd.Policy.ReworkTo = target }
}

// WithMaxVisits 设置节点最多被执行的轮数。
func WithMaxVisits(n int) NodeOption {
	return func(nd *Node) { nd.Policy.MaxVisits = n }
}

// WithVersion 给节点标注版本。NodeFunc 无法比较,修改节点逻辑时递增版本,
// 使 Workflow.Fingerprint 变化,旧 Checkpoint 不会在新逻辑上恢复。
func WithVersion(v string) NodeOption {
	return func(nd *Node) { nd.Version = v }
}

// Failure 记录最近一次触发返工的节点失败,供 ReworkTo 节点读取反馈。
type Failure struct {
	Node  NodeID
	Err   error
	Visit int // 失败发生在该节点的第几轮
}

// LastFailure 返回最近一次触发返工、且失败节点尚未重新成功的失败记录。
func (s *State) LastFailure() (Failure, bool) {
	s.failMu.RLock()
	defer s.failMu.RUnlock()
	if s.failure == nil {
		return Failure{}, false
	}
	return *s.failure, true
}

func (s *State) setFailure(f Failure) {
	s.failMu.Lock()
	defer s.failMu.Unlock()
	s.failure = &f
}

// clearFailure 在失败节点重新成功后清除记录。
func (s *State) clearFailure(node NodeID) {
	s.failMu.Lock()
	defer s.failMu.Unlock()
	if s.failure != nil && s.failure.Node == node {
		s.failure = nil
	}
}

// callNode 执行节点,按 FailurePolicy 原地重试。等待人工答复(InterruptError)不重试。
func (e *Engine) callNode(ctx context.Context, node *Node, state *State, step int, branch bool) (string, error) {
	ctx = withNode(ctx, node.ID)
	p := node.Policy
	for attempt := 0; ; attempt++ {
		key, err := e.attempt(ctx, node, state, NodeTrace{Step: step, Attempt: attempt + 1, Branch: branch})
		var ie *InterruptError
		if err == nil || errors.As(err, &ie) || attempt >= p.Retries || ctx.Err() != nil || (p.RetryIf != nil && !p.RetryIf(err)) {
			return key, err
		}
		if p.Backoff > 0 {
			t := time.NewTimer(p.Backoff)
			select {
			case <-ctx.Done():
				t.Stop()
				return key, err
			case <-t.C:
			}
		}
	}
}

// fingerprint 对图结构、节点版本与策略做 sha256。边按插入顺序参与计算
// (引擎取每个节点的第一条路由边),RouteMap 按 key 排序。
func fingerprint(id string, nodes map[NodeID]*Node, edges map[NodeID][]Edge) string {
	var b strings.Builder
	fmt.Fprintf(&b, "workflow %q\n", id)
	ids := make([]NodeID, 0, len(nodes))
	for nid := range nodes {
		ids = append(ids, nid)
	}
	slices.Sort(ids)
	for _, nid := range ids {
		n := nodes[nid]
		p := n.Policy
		fmt.Fprintf(&b, "node %q v=%q retries=%d backoff=%s retryIf=%t rework=%q max=%d\n",
			nid, n.Version, p.Retries, p.Backoff, p.RetryIf != nil, p.ReworkTo, p.MaxVisits)
	}
	froms := make([]NodeID, 0, len(edges))
	for from := range edges {
		froms = append(froms, from)
	}
	slices.Sort(froms)
	for _, from := range froms {
		for _, e := range edges[from] {
			fmt.Fprintf(&b, "edge %q->%q type=%d fanout=%q", from, e.To, e.Type, e.FanOut)
			keys := make([]string, 0, len(e.RouteMap))
			for k := range e.RouteMap {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			for _, k := range keys {
				fmt.Fprintf(&b, " %q=%q", k, e.RouteMap[k])
			}
			b.WriteByte('\n')
		}
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}
