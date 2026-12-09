package llmcheckpoint_test

import (
	"context"
	"errors"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent/workflow"
	"github.com/rushteam/beauty/contrib/llmcheckpoint"
)

func workflowStores(t *testing.T) map[string]workflow.CheckpointStore {
	t.Helper()
	sq, err := llmcheckpoint.NewSQLite(":memory:", llmcheckpoint.WithSQLiteMaxWorkflowCheckpoints(2))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sq.Close() })
	mr := miniredis.RunT(t)
	rs, err := llmcheckpoint.NewRedis(redis.NewClient(&redis.Options{Addr: mr.Addr()}), llmcheckpoint.WithMaxWorkflowCheckpoints(2))
	if err != nil {
		t.Fatal(err)
	}
	return map[string]workflow.CheckpointStore{"sqlite": sq, "redis": rs}
}

// approvalWorkflow: draft → review(人工关口) → publish。
func approvalWorkflow(t *testing.T) *workflow.Workflow {
	t.Helper()
	wf, err := workflow.NewBuilder("approval").
		AddNode("draft", func(_ context.Context, s *workflow.State) (string, error) {
			s.Set("draft", "v1")
			return "", nil
		}).
		AddNode("review", workflow.ApprovalNode("请审核", nil)).
		AddNode("publish", func(_ context.Context, s *workflow.State) (string, error) {
			v, _ := workflow.GetTyped[string](s, "draft")
			s.SetOutput(&llm.Response{Content: v})
			return "", nil
		}).
		SetEntryPoint("draft").AddEdge("draft", "review").AddEdge("review", "publish").SetFinishPoint("publish").
		Build()
	if err != nil {
		t.Fatal(err)
	}
	return wf
}

func TestWorkflowCheckpointStores(t *testing.T) {
	for name, store := range workflowStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			if _, err := store.LatestCheckpoint(ctx, "run-1"); !errors.Is(err, workflow.ErrNoCheckpoint) {
				t.Fatalf("空 run 应返回 ErrNoCheckpoint: %v", err)
			}

			wf := approvalWorkflow(t)
			_, err := workflow.NewEngine(wf, workflow.WithCheckpointStore(store)).Run(ctx, llm.Request{}, workflow.WithRunID("run-1"))
			if _, ok := errors.AsType[*workflow.InterruptError](err); !ok {
				t.Fatalf("应停在关口: %v", err)
			}
			latest, err := store.LatestCheckpoint(ctx, "run-1")
			if err != nil || latest.Interrupt == nil || latest.CurrentNode != "review" {
				t.Fatalf("latest = %+v err = %v", latest, err)
			}

			out, err := workflow.NewEngine(wf, workflow.WithCheckpointStore(store)).
				ResumeRun(ctx, "run-1", workflow.WithAnswer(workflow.Answer{Approved: true}))
			if err != nil || out.Content != "v1" {
				t.Fatalf("out = %v err = %v", out, err)
			}

			list, err := store.ListCheckpoints(ctx, "run-1")
			if err != nil {
				t.Fatal(err)
			}
			if len(list) != 2 || list[1].CurrentNode != "publish" {
				t.Fatalf("应按顺序保留最近 2 个检查点, got %d", len(list))
			}

			if err := store.DeleteCheckpoints(ctx, "run-1"); err != nil {
				t.Fatal(err)
			}
			if list, _ := store.ListCheckpoints(ctx, "run-1"); len(list) != 0 {
				t.Fatalf("删除后仍有 %d 个", len(list))
			}
		})
	}
}
