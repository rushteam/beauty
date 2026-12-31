package llmservice

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/pkg/api/audit"
	"github.com/rushteam/beauty/pkg/api/authz"
	"github.com/rushteam/beauty/pkg/service/console/control"
)

// 示例把方法权限和单个 run 的归属检查分开，实际应用从认证中间件取得主体。
func ExampleAgentService_Inspect() {
	ctx := authz.ContextWithSubject(context.Background(), authz.Subject{ID: "owner", Roles: []string{"viewer"}})
	store := agent.NewMemoryCheckpointStore()
	runner := &agent.Runner{Name: "example", Client: stubClient{content: "ok"}, Store: store}
	svc := New("example", runner, WithStore(store))
	var id string
	for ev, err := range runner.Run(ctx, llm.Request{Messages: []llm.Message{{Role: llm.User, Content: "hello"}}}) {
		if err != nil {
			panic(err)
		}
		id = ev.RunID
	}
	allow := func(ctx context.Context, runID string) bool {
		user, ok := authz.SubjectFromContext(ctx)
		return ok && user.ID == "owner" && runID != "" && runID == id
	}
	policy := authz.NewRBAC().Grant("viewer", control.Read, "agent.inspect").Grant("viewer", control.Read, "agent.wait").Grant("operator", control.Write, "agent.cancel")
	registry := control.New(policy, audit.SinkFunc(func(_ context.Context, e audit.Entry) error {
		fmt.Println(e.Method, e.ResourceID, e.Status)
		return nil
	}))
	type input struct {
		RunID string `json:"run_id"`
	}
	for _, name := range []string{"agent.inspect", "agent.wait", "agent.cancel"} {
		m := control.Method{Name: name, ReadOnly: name != "agent.cancel", InputSchema: json.RawMessage(`{"type":"object","properties":{"run_id":{"type":"string"}},"required":["run_id"],"additionalProperties":false}`)}
		err := control.Register(registry, m, func(ctx context.Context, in input) (any, error) {
			if !allow(ctx, in.RunID) {
				return nil, control.ErrDenied
			}
			switch name {
			case "agent.inspect":
				return svc.Inspect(ctx, in.RunID)
			case "agent.wait":
				waitCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
				defer cancel()
				return svc.Wait(waitCtx, in.RunID)
			default:
				return nil, svc.Cancel(ctx, in.RunID)
			}
		})
		if err != nil {
			panic(err)
		}
	}
	args, _ := json.Marshal(input{RunID: id})
	for _, name := range []string{"agent.inspect", "agent.wait", "agent.cancel"} {
		b, err := registry.Call(ctx, name, args)
		if err == nil {
			var info RunInfo
			if err := json.Unmarshal(b, &info); err != nil {
				panic(err)
			}
			fmt.Println(info.LastEvent)
		}
	}
	// Output:
	// call agent.inspect 200
	// run.completed
	// call agent.wait 200
	// run.completed
	// call agent.cancel 403
}
