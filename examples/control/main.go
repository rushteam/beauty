// 仅监听回环地址。启动前为服务端和 CLI 设置同一个随机 BEAUTY_CTL_TOKEN。
package main

import (
	"context"
	"crypto/subtle"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/rushteam/beauty"
	"github.com/rushteam/beauty/pkg/api/audit"
	"github.com/rushteam/beauty/pkg/api/authz"
	"github.com/rushteam/beauty/pkg/service/console/control"
)

func main() {
	token := os.Getenv("BEAUTY_CTL_TOKEN")
	if len(token) < 32 {
		log.Fatal("请先设置至少 32 字节的随机 BEAUTY_CTL_TOKEN")
	}
	auth := authz.NewRBAC().Grant("viewer", control.Read, "app.status").Grant("viewer", control.Read, "activity.list").Grant("viewer", control.Watch, "events")
	r := control.New(auth, audit.SinkFunc(func(_ context.Context, e audit.Entry) error {
		log.Printf("user=%s operation=%s resource=%s status=%d", e.UserID, e.Method, e.ResourceID, e.Status)
		return nil
	}))
	api := http.StripPrefix("/control", r.Handler())
	mux := http.NewServeMux()
	mux.HandleFunc("/control/", func(w http.ResponseWriter, q *http.Request) {
		if subtle.ConstantTimeCompare([]byte(q.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		ctx := authz.ContextWithSubject(q.Context(), authz.Subject{ID: "local", Roles: []string{"viewer"}})
		api.ServeHTTP(w, q.WithContext(ctx))
	})
	app := beauty.New(beauty.WithWebServer("127.0.0.1:6070", mux), beauty.WithServiceErrorPropagation(true))
	err := control.Register(r, control.Method{Name: "app.status", Description: "服务启动状态", ReadOnly: true}, func(context.Context, struct{}) (any, error) {
		return map[string]bool{"ready": app.Ready(), "services_ready": app.ServicesReady()}, nil
	})
	if err != nil {
		log.Fatal(err)
	}
	activities, err := control.NewActivities(r, "activity.list", 16)
	if err != nil {
		log.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for i := int64(0); ; i++ {
			_ = activities.Report(control.Activity{ID: "demo", State: "working", Message: "示例计数", Current: i})
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	if err := app.Start(ctx); err != nil {
		log.Fatal(err)
	}
}
