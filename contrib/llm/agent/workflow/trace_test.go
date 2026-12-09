package workflow_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/llm/agent/workflow"
)

type traceLog struct {
	mu     sync.Mutex
	traces []workflow.NodeTrace
}

func (l *traceLog) add(_ context.Context, t workflow.NodeTrace) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.traces = append(l.traces, t)
}

func TestNodeTraceRetriesAndPause(t *testing.T) {
	fn, _ := flaky(2, errors.New("transient"))
	var log traceLog
	eng := workflow.NewEngine(single(t, fn, workflow.WithRetry(2, 0)), workflow.WithNodeTrace(log.add))
	if _, err := eng.Run(context.Background(), llm.Request{}, workflow.WithRunID("r1")); err != nil {
		t.Fatal(err)
	}
	if len(log.traces) != 3 {
		t.Fatalf("每次尝试一条, got %d", len(log.traces))
	}
	for i, tr := range log.traces {
		if tr.RunID != "r1" || tr.Workflow != "single" || tr.Node != "n" || tr.Step != 1 || tr.Attempt != i+1 || tr.Start.IsZero() {
			t.Fatalf("trace[%d] = %+v", i, tr)
		}
		if (tr.Err != nil) != (i < 2) {
			t.Fatalf("trace[%d].Err = %v", i, tr.Err)
		}
	}

	log = traceLog{}
	var calls []string
	eng = workflow.NewEngine(approvalFlow(t, &calls), workflow.WithNodeTrace(log.add))
	_, err := eng.Run(context.Background(), llm.Request{})
	pausedAt(t, err, "review")
	last := log.traces[len(log.traces)-1]
	if last.Node != "review" || !last.Paused() {
		t.Fatalf("关口应记录为暂停: %+v", last)
	}
}

func TestNodeTraceFanOutBranches(t *testing.T) {
	noop := func(context.Context, *workflow.State) (string, error) { return "", nil }
	wf, err := workflow.NewBuilder("fan").
		AddNode("split", noop).AddNode("x", noop).AddNode("y", noop).AddNode("join", noop).
		SetEntryPoint("split").AddFanOut("split", "x", "y").AddFanIn([]workflow.NodeID{"x", "y"}, "join").SetFinishPoint("join").
		Build()
	if err != nil {
		t.Fatal(err)
	}
	var log traceLog
	if _, err := workflow.NewEngine(wf, workflow.WithNodeTrace(log.add)).Run(context.Background(), llm.Request{}); err != nil {
		t.Fatal(err)
	}
	branches := map[workflow.NodeID]bool{}
	for _, tr := range log.traces {
		if tr.Branch {
			branches[tr.Node] = true
			if tr.Step != 1 || tr.RunID == "" {
				t.Fatalf("分支应带发起步号与 runID: %+v", tr)
			}
		}
	}
	if len(log.traces) != 4 || !branches["x"] || !branches["y"] {
		t.Fatalf("traces = %+v", log.traces)
	}
}

type spanKey struct{}

type recSpan struct {
	name  string
	attrs map[string]any
	err   error
	ended bool
}

func (s *recSpan) SetAttribute(k string, v any) { s.attrs[k] = v }
func (s *recSpan) RecordError(err error)        { s.err = err }
func (s *recSpan) End()                         { s.ended = true }

type recTracer struct {
	mu    sync.Mutex
	spans []*recSpan
}

func (r *recTracer) Start(ctx context.Context, name string, kind agent.SpanKind) (context.Context, agent.Span) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := &recSpan{name: name, attrs: map[string]any{"kind": kind}}
	r.spans = append(r.spans, s)
	return context.WithValue(ctx, spanKey{}, s), s
}

func TestTracerSpans(t *testing.T) {
	var inner []*recSpan
	fail := errors.New("boom")
	wf, err := workflow.NewBuilder("traced").
		AddNode("a", func(ctx context.Context, _ *workflow.State) (string, error) {
			s, _ := ctx.Value(spanKey{}).(*recSpan)
			inner = append(inner, s)
			return "go", nil
		}).
		AddNode("b", func(context.Context, *workflow.State) (string, error) { return "", fail }).
		SetEntryPoint("a").AddEdge("a", "b").SetFinishPoint("b").
		Build()
	if err != nil {
		t.Fatal(err)
	}
	tr := &recTracer{}
	_, err = workflow.NewEngine(wf, workflow.WithTracer(tr)).Run(context.Background(), llm.Request{})
	if !errors.Is(err, fail) {
		t.Fatalf("err = %v", err)
	}
	if len(tr.spans) != 2 {
		t.Fatalf("spans = %d", len(tr.spans))
	}
	a, b := tr.spans[0], tr.spans[1]
	if len(inner) != 1 || inner[0] != a {
		t.Fatal("节点 ctx 应携带其 span,内部调用才能挂成子 span")
	}
	if a.name != "workflow.node" || a.attrs["kind"] != agent.SpanWorkflow || a.attrs["workflow.node"] != "a" ||
		a.attrs["workflow.route_key"] != "go" || a.attrs["workflow.id"] != "traced" || !a.ended || a.err != nil {
		t.Fatalf("span a = %+v", a)
	}
	if !errors.Is(b.err, fail) || !b.ended || b.attrs["workflow.step"] != 2 {
		t.Fatalf("span b = %+v", b)
	}
}

func TestMermaid(t *testing.T) {
	noop := func(context.Context, *workflow.State) (string, error) { return "", nil }
	wf, err := workflow.NewBuilder("m").
		AddNode("classify", noop).
		AddNode(`say "hi"`, noop, workflow.WithRetry(2, 0), workflow.WithMaxVisits(3)).
		AddNode("split", noop).AddNode("x", noop).AddNode("y", noop).AddNode("join", noop, workflow.WithReworkTo("split")).
		SetEntryPoint("classify").
		AddConditionalEdge("classify", map[string]workflow.NodeID{"greet": `say "hi"`}, "split").
		AddEdge(`say "hi"`, workflow.EndNode).
		AddFanOut("split", "x", "y").AddFanIn([]workflow.NodeID{"x", "y"}, "join").SetFinishPoint("join").
		Build()
	if err != nil {
		t.Fatal(err)
	}
	got := wf.Mermaid(workflow.MermaidDirection("LR"))
	// 节点别名按 ID 排序:classify=n0 join=n1 say=n2 split=n3 x=n4 y=n5
	for _, want := range []string{
		"flowchart LR\n",
		"wf_start((start))",
		`n2["say #quot;hi#quot;<br/>retry 2 · max 3"]`,
		"wf_start --> n0",
		`n0 -->|"default"| n3`,
		`n0 -->|"greet"| n2`,
		"n2 --> wf_end",
		"n3 ==> n4",
		"n3 ==> n5",
		"n4 -.->|join| n1",
		"n1 -.->|rework| n3",
		"n1 --> wf_end",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("缺少 %q:\n%s", want, got)
		}
	}
	if wf.Mermaid() != wf.Mermaid() {
		t.Fatal("输出应稳定")
	}

	var calls []string
	_, err = workflow.NewEngine(approvalFlow(t, &calls)).Run(context.Background(), llm.Request{})
	cp := pausedAt(t, err, "review")
	got = approvalFlow(t, &calls).Mermaid(workflow.MermaidHighlight(cp))
	// draft=n0 publish=n1 review=n2
	for _, want := range []string{"class n0 done", "class n2 paused", "n2 -.->|rework| n0"} {
		if !strings.Contains(got, want) {
			t.Fatalf("缺少 %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "class n1") {
		t.Fatalf("未执行节点不应着色:\n%s", got)
	}
}
