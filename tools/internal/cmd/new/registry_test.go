package new

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rushteam/beauty/tools/internal/entity"
)

func TestEtcdScaffoldingIsOptional(t *testing.T) {
	for _, template := range []string{"web-service", "grpc-service", "cron-service", "unified", "clean"} {
		for _, withEtcd := range []bool{false, true} {
			mode := "default"
			if withEtcd {
				mode = "etcd"
			}
			t.Run(template+"/"+mode, func(t *testing.T) {
				conf := &entity.Project{
					Name:       "demo",
					Module:     "example.com/demo",
					Path:       filepath.Join(t.TempDir(), "demo"),
					Template:   template,
					WithEtcd:   withEtcd,
					WithDocker: true,
					EnableWeb:  template == "unified" || template == "web-service" || template == "clean",
					EnableGrpc: template == "grpc-service",
					EnableCron: template == "cron-service",
				}
				if err := createProject(conf, false); err != nil {
					t.Fatal(err)
				}
				if err := renderAddons(conf, false); err != nil {
					t.Fatal(err)
				}

				startupPath := "main.go"
				if template == "clean" {
					startupPath = "internal/bootstrap/bootstrap.go"
				}
				for _, check := range []struct{ path, marker string }{
					{startupPath, "beauty.WithRegistry(registry.New(cfg))"},
					{"config/dev/app.yaml", "registry:\n"},
					{"docker-compose.yml", "  etcd:\n"},
					{"docker-compose.yml", "      - etcd\n"},
					{"docker-compose.yml", "BEAUTY_ETCD_ENDPOINT=etcd:2379"},
				} {
					data, err := os.ReadFile(filepath.Join(conf.Path, check.path))
					if err != nil {
						t.Fatal(err)
					}
					if strings.Contains(string(data), check.marker) != withEtcd {
						t.Errorf("%s: %q existence should be %v", check.path, check.marker, withEtcd)
					}
				}

				path := filepath.Join(conf.Path, "internal/infra/registry/registry.go")
				data, err := os.ReadFile(path)
				if withEtcd {
					if err != nil || !strings.Contains(string(data), "pkg/service/discover/etcdv3") {
						t.Fatalf("expected generated etcd adapter, got %v", err)
					}
				} else if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("no registry adapter should be generated, got %v", err)
				}
			})
		}
	}
}
