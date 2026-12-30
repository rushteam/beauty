package agent

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"
	"sync"

	"github.com/rushteam/beauty/contrib/llm"
)

// ==== Runner 策略包装器 ====

// Selector 从若干候选响应里挑一个。
type Selector func(ctx context.Context, req llm.Request, cands []*llm.Response) (int, error)

// LongestSelector 选 Content 最长的候选。
func LongestSelector(_ context.Context, _ llm.Request, cands []*llm.Response) (int, error) {
	best, bestLen := 0, -1
	for i, c := range cands {
		if c != nil && len(c.Content) > bestLen {
			best, bestLen = i, len(c.Content)
		}
	}
	return best, nil
}

// ErrNoConsensus 表示没有候选达到约定票数。
var ErrNoConsensus = errors.New("agent: no consensus")

// VoteSelector 按 key 分组计票。nil 使用去除首尾空白的正文。
// minVotes<=0 时要求过半。空票不计入得票,最高票并列时返回 ErrNoConsensus。
func VoteSelector(minVotes int, key func(*llm.Response) string) Selector {
	if key == nil {
		key = func(r *llm.Response) string { return strings.TrimSpace(r.Content) }
	}
	return func(ctx context.Context, _ llm.Request, cands []*llm.Response) (int, error) {
		counts := map[string]int{}
		first := map[string]int{}
		for i, r := range cands {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			if r == nil {
				continue
			}
			k := key(r)
			if k == "" {
				continue
			}
			if counts[k] == 0 {
				first[k] = i
			}
			counts[k]++
		}
		best, index := 0, -1
		for k, n := range counts {
			if n > best {
				best, index = n, first[k]
			} else if n == best {
				index = -1
			}
		}
		need := minVotes
		if need <= 0 {
			need = len(cands)/2 + 1
		}
		if index < 0 || best < need {
			return 0, ErrNoConsensus
		}
		return index, nil
	}
}

// BestOfN 并行采样 N 次后择优。底层若 Paused,该候选视为失败(需 SyncHITL 包装)。
type BestOfN struct {
	Agent  Agent
	N      int
	Select Selector
}

var _ Agent = (*BestOfN)(nil)

func (b *BestOfN) Run(ctx context.Context, req llm.Request, opts ...Option) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		out := b.runSync(ctx, req, opts...)
		if out.Usage != (llm.Usage{}) && !yield(Event{Type: EventStep, RunID: out.RunID, Response: &llm.Response{Usage: out.Usage}}, nil) {
			return
		}
		switch out.Status {
		case StatusDone:
			yield(Event{Type: EventFinal, Response: out.Response, RunID: out.RunID, Verification: out.Verification}, nil)
		case StatusPaused:
			yield(Event{Type: EventPaused, Response: out.Response, RunID: out.RunID, Requirements: out.Requirements}, nil)
		default:
			yield(Event{Type: EventError, Response: out.Response, RunID: out.RunID, Err: out.Err}, out.Err)
		}
	}
}

func (b *BestOfN) runSync(ctx context.Context, req llm.Request, opts ...Option) (result RunOutcome) {
	if b.Agent == nil {
		return outcomeError("", nil, nil, fmt.Errorf("agent: BestOfN has nil Agent"))
	}
	n := b.N
	if n <= 1 {
		return CollectOutcome(b.Agent.Run(ctx, req, opts...))
	}

	outs := make([]RunOutcome, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			outs[i] = CollectOutcome(b.Agent.Run(ctx, req.Clone(), opts...))
		}(i)
	}
	wg.Wait()

	// 包括失败候选和未达共识时的用量,不改写胜出响应。
	defer func() {
		for _, out := range outs {
			result.Usage = result.Usage.Add(out.Usage)
		}
	}()
	var candidates []int
	var cands []*llm.Response
	var firstErr error
	runID := ""
	for i := range n {
		switch outs[i].Status {
		case StatusDone:
			if outs[i].Response != nil {
				cands = append(cands, outs[i].Response)
				candidates = append(candidates, i)
			}
			if runID == "" {
				runID = outs[i].RunID
			}
		case StatusPaused:
			if firstErr == nil {
				firstErr = fmt.Errorf("agent: BestOfN candidate paused; wrap inner with SyncHITL")
			}
		default:
			if firstErr == nil && outs[i].Err != nil {
				firstErr = outs[i].Err
			}
		}
	}
	if len(cands) == 0 {
		if firstErr != nil {
			return outcomeError(runID, nil, nil, fmt.Errorf("agent: BestOfN all %d candidates failed: %w", n, firstErr))
		}
		return outcomeError(runID, nil, nil, fmt.Errorf("agent: BestOfN produced no candidates"))
	}

	sel := b.Select
	if sel == nil {
		sel = LongestSelector
	}
	idx, err := sel(ctx, req, cands)
	if err != nil {
		return outcomeError(runID, nil, nil, fmt.Errorf("agent: BestOfN select: %w", err))
	}
	if idx < 0 || idx >= len(cands) {
		return outcomeError(runID, nil, nil, fmt.Errorf("agent: BestOfN selector returned out-of-range index %d (have %d)", idx, len(cands)))
	}
	winner := outs[candidates[idx]]
	winner.Usage = llm.Usage{}
	return winner
}

func (b *BestOfN) Continue(ctx context.Context, runID string, resolutions []Resolution, opts ...Option) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		err := fmt.Errorf("agent: BestOfN.Continue not supported")
		yield(Event{Type: EventError, RunID: runID, Err: err}, err)
	}
}

func (b *BestOfN) Info() Info {
	if b.Agent == nil {
		return Info{}
	}
	in := b.Agent.Info()
	in.Description = fmt.Sprintf("best-of-%d(%s)", b.N, in.Description)
	return in
}

// Verifier 校验一次响应是否达标。
type Verifier func(ctx context.Context, resp *llm.Response) (ok bool, feedback string, err error)

func (v *VerifyLoop) Info() Info {
	if v.Agent == nil {
		return Info{}
	}
	in := v.Agent.Info()
	in.Description = "verify-loop(" + in.Description + ")"
	return in
}

// ErrVerificationFailed 表示严格校验用完轮次仍未通过。
var ErrVerificationFailed = errors.New("agent: verification failed after max rounds")

// Verification 描述一轮校验。Round 从 1 开始。Exhausted 表示未通过且已无重试机会。
type Verification struct {
	Round     int
	Passed    bool
	Exhausted bool
	Feedback  string
}

// VerifyLoop 逐轮校验并带反馈重跑。默认最多三轮,未通过仍返回最后回复。
// Strict 使耗尽轮次成为 ErrVerificationFailed。审批续跑沿用当前轮次。
type VerifyLoop struct {
	Agent      Agent
	Verify     Verifier
	MaxRounds  int
	Strict     bool
	Store      RunStore
	once       sync.Once
	continuing sync.Map
}

var _ Agent = (*VerifyLoop)(nil)

func (v *VerifyLoop) Run(ctx context.Context, req llm.Request, opts ...Option) iter.Seq2[Event, error] {
	return v.run(ctx, req, "", nil, opts)
}

func (v *VerifyLoop) Continue(ctx context.Context, id string, resolutions []Resolution, opts ...Option) iter.Seq2[Event, error] {
	if id == "" {
		return func(yield func(Event, error) bool) {
			err := errors.New("agent: VerifyLoop missing runID")
			yield(Event{Type: EventError, Err: err}, err)
		}
	}
	return v.run(ctx, llm.Request{}, id, resolutions, opts)
}

func (v *VerifyLoop) run(ctx context.Context, input llm.Request, resumeID string, resolutions []Resolution, opts []Option) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		v.once.Do(func() {
			if v.Store == nil {
				v.Store = NewMemoryRunStore()
			}
		})
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		id := resumeID
		req := input
		req.Messages = cloneMessages(input.Messages)
		fail := func(err error) { yield(Event{Type: EventError, RunID: id, Err: err}, err) }
		if v.Agent == nil {
			fail(errors.New("agent: VerifyLoop has nil Agent"))
			return
		}
		round := 1
		var child string
		if id == "" {
			id = newRunID()
		} else {
			claim := new(int)
			if _, busy := v.continuing.LoadOrStore(id, claim); busy {
				fail(ErrRunClaimed)
				return
			}
			defer v.continuing.CompareAndDelete(id, claim)
			snap, err := v.Store.Load(ctx, id)
			if err != nil {
				fail(err)
				return
			}
			if snap == nil || snap.Kind != "verify" || snap.ChildRunID == "" {
				fail(fmt.Errorf("agent: VerifyLoop unknown runID %q", id))
				return
			}
			req, round, child = snap.Request, snap.Step+1, snap.ChildRunID
		}
		limit := v.MaxRounds
		if limit <= 0 {
			limit = 3
		}
		for {
			if err := ctx.Err(); err != nil {
				fail(err)
				return
			}
			var seq iter.Seq2[Event, error]
			if child != "" {
				seq = v.Agent.Continue(ctx, child, resolutions, opts...)
			} else {
				seq = v.Agent.Run(ctx, req, opts...)
			}
			out, stopped := verifyChild(seq, id, yield, cancel)
			if stopped {
				return
			}
			if out.Status == StatusPaused {
				snap := &RunSnapshot{Kind: "verify", Request: req, Messages: req.Messages, ChildRunID: out.RunID, Step: round - 1, Requirements: out.Requirements}
				if err := v.Store.Save(ctx, id, snap); err != nil {
					fail(err)
					return
				}
				if resumeID != "" {
					v.continuing.Delete(id)
				}
				yield(Event{Type: EventPaused, RunID: id, Requirements: out.Requirements, Response: out.Response}, nil)
				return
			}
			if out.Err != nil {
				fail(out.Err)
				return
			}
			if child != "" {
				if err := v.Store.Delete(ctx, id); err != nil {
					fail(err)
					return
				}
				child = ""
			}
			if !out.IsDone() || out.Response == nil {
				fail(errors.New("agent: VerifyLoop missing final response"))
				return
			}
			final := Event{Type: EventFinal, RunID: id, Response: out.Response}
			if v.Verify == nil {
				yield(final, nil)
				return
			}
			ok, feedback, err := v.Verify(ctx, out.Response)
			if err != nil {
				fail(fmt.Errorf("agent: VerifyLoop verify: %w", err))
				return
			}
			check := Verification{Round: round, Passed: ok, Exhausted: !ok && round >= limit, Feedback: feedback}
			notice := check
			if !yield(Event{Type: EventVerification, Step: round, RunID: id, Verification: &notice}, nil) {
				return
			}
			if ok || check.Exhausted {
				final.Verification = &check
				if !ok && v.Strict {
					final.Type = EventError
					final.Err = ErrVerificationFailed
				}
				yield(final, final.Err)
				return
			}
			req.Messages = append(req.Messages, llm.Message{Role: llm.Assistant, Content: out.Response.Content},
				llm.Message{Role: llm.User, Content: feedback, Source: llm.SourceMiddleware})
			round++
		}
	}
}

// 只对外提交验收后的终态。保留模型步骤、工具和返工信号,不流出草稿 token。
// 只有终态用量的组合器补一条计量步骤,避免其他轮次有 Step 时漏算。
func verifyChild(seq iter.Seq2[Event, error], id string, yield func(Event, error) bool, cancel context.CancelFunc) (RunOutcome, bool) {
	stopped, steps := false, false
	out := CollectOutcome(func(collect func(Event, error) bool) {
		for ev, err := range seq {
			if !collect(ev, err) {
				return
			}
			if ev.Type == EventStep && ev.Response != nil {
				steps = true
			}
			if ev.Type != EventToken && !stopped {
				ev.RunID = id
				stopped = !yield(ev, nil)
				if stopped {
					cancel()
				}
			}
		}
	})
	if !steps && !stopped && out.Usage != (llm.Usage{}) {
		stopped = !yield(Event{Type: EventStep, RunID: id, Response: &llm.Response{Usage: out.Usage}}, nil)
	}
	return out, stopped
}
