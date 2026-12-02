package agent_test

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"testing"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
)

// flakyStream 前 failures 次流式调用先吐出 "partial" 再报 err,之后正常返回 "full"。
type flakyStream struct {
	failures int
	err      error
	calls    int
}

func (f *flakyStream) Generate(context.Context, llm.Request) (*llm.Response, error) {
	return nil, errors.New("generate should not be called")
}

func (f *flakyStream) Stream(context.Context, llm.Request) iter.Seq2[llm.Chunk, error] {
	f.calls++
	fail := f.calls <= f.failures
	return func(yield func(llm.Chunk, error) bool) {
		if fail {
			if !yield(llm.Chunk{Delta: "partial"}, nil) {
				return
			}
			yield(llm.Chunk{}, f.err)
			return
		}
		yield(llm.Chunk{Delta: "full"}, nil)
	}
}

func runStreaming(r *agent.Runner) (tokens []string, discards int, final *llm.Response, err error) {
	for ev, e := range r.Run(context.Background(), llm.Request{Model: "m"}) {
		if e != nil {
			return tokens, discards, nil, e
		}
		switch ev.Type {
		case agent.EventToken:
			tokens = append(tokens, ev.Result)
		case agent.EventDiscard:
			discards++
			tokens = nil
		case agent.EventFinal:
			final = ev.Response
		}
	}
	return tokens, discards, final, nil
}

func TestRunner_RegeneratesAfterPartialStall(t *testing.T) {
	fc := &flakyStream{failures: 2, err: fmt.Errorf("x: %w", llm.ErrStreamStalled)}
	r := &agent.Runner{Client: fc, Recovery: &agent.Recovery{MaxRegenerations: 2}}
	tokens, discards, final, err := runStreaming(r)
	if err != nil {
		t.Fatal(err)
	}
	if discards != 2 || fc.calls != 3 {
		t.Fatalf("discards=%d calls=%d, want 2/3", discards, fc.calls)
	}
	if final == nil || final.Content != "full" || len(tokens) != 1 || tokens[0] != "full" {
		t.Fatalf("final=%+v tokens=%v", final, tokens)
	}
}

func TestRunner_RegenerateBudgetExhausted(t *testing.T) {
	fc := &flakyStream{failures: 5, err: fmt.Errorf("x: %w", llm.ErrStreamStalled)}
	r := &agent.Runner{Client: fc, Recovery: &agent.Recovery{MaxRegenerations: 1}}
	_, discards, _, err := runStreaming(r)
	if !errors.Is(err, llm.ErrStreamStalled) {
		t.Fatalf("err = %v, want ErrStreamStalled", err)
	}
	if discards != 1 || fc.calls != 2 {
		t.Fatalf("discards=%d calls=%d, want 1/2", discards, fc.calls)
	}
}

func TestRunner_NoRegenerateByDefaultOrOnPermanentError(t *testing.T) {
	for name, tc := range map[string]struct {
		rec *agent.Recovery
		err error
	}{
		"default":   {nil, fmt.Errorf("x: %w", llm.ErrStreamStalled)},
		"permanent": {&agent.Recovery{MaxRegenerations: 3}, errors.New("openai: status 401 Unauthorized")},
	} {
		t.Run(name, func(t *testing.T) {
			fc := &flakyStream{failures: 1, err: tc.err}
			r := &agent.Runner{Client: fc, Recovery: tc.rec}
			_, discards, _, err := runStreaming(r)
			if err == nil || discards != 0 || fc.calls != 1 {
				t.Fatalf("err=%v discards=%d calls=%d", err, discards, fc.calls)
			}
		})
	}
}
