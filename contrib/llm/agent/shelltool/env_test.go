//go:build !windows

package shelltool_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent/shelltool"
)

// macOS 首次执行新建的可执行文件要做安全扫描,并发跑测试时可能超过默认的 2s。
const probeTimeout = 30 * time.Second

// fakeBin 在临时目录造可执行脚本并把 PATH 只指向它,每次被调用时往 calls 追加一行。
func fakeBin(t *testing.T, scripts map[string]string) (calls string) {
	t.Helper()
	dir := t.TempDir()
	calls = filepath.Join(dir, "calls")
	for name, body := range scripts {
		script := "#!/bin/sh\necho " + name + " >> " + calls + "\n" + body + "\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	return calls
}

func TestProbe(t *testing.T) {
	sh, err := os.ReadFile("/bin/sh")
	if err != nil || len(sh) == 0 {
		t.Skip("需要 /bin/sh")
	}
	fakeBin(t, map[string]string{
		"fakecli": `[ "$1" = "--version" ] && printf '\n  fakecli 1.2.3  \nbuild abc\n'`,
		"go":      `[ "$1" = "version" ] && echo "go version go9.9 test/arch"`,
		"quiet":   `exit 1`,
	})
	env := shelltool.Probe(context.Background(), shelltool.ProbeConfig{
		Shell: "/bin/sh", WorkDir: "/work", Commands: []string{"fakecli", "go", "quiet", "absent"}, Timeout: probeTimeout,
	})
	want := map[string]string{"fakecli": "fakecli 1.2.3", "go": "go version go9.9 test/arch", "quiet": ""}
	if len(env.Tools) != len(want) {
		t.Fatalf("tools = %v", env.Tools)
	}
	for k, v := range want {
		if got, ok := env.Tools[k]; !ok || got != v {
			t.Fatalf("tools[%s] = %q, want %q", k, got, v)
		}
	}
	if !slices.Equal(env.Missing, []string{"absent"}) || env.WorkDir != "/work" || env.Shell != "/bin/sh" || env.OS == "" {
		t.Fatalf("env = %+v", env)
	}

	p := env.Prompt()
	for _, s := range []string{"<environment>", "Shell: /bin/sh", "工作目录: /work", "- fakecli: fakecli 1.2.3", "- quiet\n", "未安装: absent"} {
		if !strings.Contains(p, s) {
			t.Fatalf("prompt 缺少 %q:\n%s", s, p)
		}
	}
	if strings.Index(p, "- fakecli") > strings.Index(p, "- go") {
		t.Fatal("命令应按名字排序")
	}
}

func TestEnvProviderCaches(t *testing.T) {
	calls := fakeBin(t, map[string]string{"fakecli": "echo fakecli 1.0"})
	p := shelltool.NewEnvProvider(shelltool.ProbeConfig{Commands: []string{"fakecli"}, Timeout: probeTimeout})
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 首个请求的 ctx 已取消也不应得到残缺结果

	for range 2 {
		req := &llm.Request{System: "base"}
		if _, tools, err := p.Invoking(ctx, req); err != nil || tools != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(req.System, "base\n\n<environment>") || !strings.Contains(req.System, "fakecli: fakecli 1.0") {
			t.Fatalf("system = %q", req.System)
		}
	}
	count := func() int {
		b, _ := os.ReadFile(calls)
		return strings.Count(string(b), "fakecli")
	}
	if count() != 1 {
		t.Fatalf("应只探测一次, got %d", count())
	}
	p.Refresh()
	p.Invoking(context.Background(), &llm.Request{})
	if count() != 2 {
		t.Fatalf("Refresh 后应重新探测, got %d", count())
	}
}
