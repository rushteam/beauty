package llmsandbox_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/rushteam/beauty/contrib/llmsandbox"
)

func TestSandboxModes(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "input"), []byte("input"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []llmsandbox.Mode{llmsandbox.ReadOnly, llmsandbox.WorkspaceWrite} {
		t.Run(string(mode), func(t *testing.T) {
			sandbox, err := llmsandbox.New(llmsandbox.Config{Mode: mode, Workspace: dir})
			if err != nil {
				if runtime.GOOS != "darwin" && runtime.GOOS != "linux" || runtime.GOOS == "linux" && strings.Contains(err.Error(), "bubblewrap") {
					t.Skip(err)
				}
				t.Fatal(err)
			}
			if _, err := sandbox.Start(context.Background(), "sh", nil, filepath.Dir(outside), io.Discard); err == nil {
				t.Fatal("accepted work directory outside workspace")
			}
			run := func(command string, args ...string) (string, int) {
				t.Helper()
				var out bytes.Buffer
				wait, err := sandbox.Start(context.Background(), "sh", append([]string{"-c", command, "sh"}, args...), "", &out)
				if err != nil {
					t.Fatal(err)
				}
				code, err := wait()
				if err != nil {
					t.Fatalf("wait: %v, output: %q", err, out.String())
				}
				return out.String(), code
			}
			out, code := run("cat input")
			if code != 0 || out != "input" {
				if strings.Contains(out, "sandbox_apply: Operation not permitted") ||
					strings.Contains(out, "bwrap: No permissions to create") ||
					strings.Contains(out, "bwrap: Creating new namespace failed: Operation not permitted") {
					t.Skipf("OS isolation unavailable inside the test environment: %s", out)
				}
				t.Fatalf("workspace read: %q, exit code %d", out, code)
			}
			if out, code := run(`cat "$1"`, outside); code == 0 {
				t.Fatalf("read outside the workspace: %q", out)
			}
			out, code = run("printf data > written")
			if (code == 0) != (mode == llmsandbox.WorkspaceWrite) {
				t.Fatalf("workspace write: %q, exit code %d", out, code)
			}
			if out, code := run(`printf changed > "$1"`, outside); code == 0 {
				t.Fatalf("wrote outside the workspace: %q", out)
			}
			t.Run("cancel", func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				wait, err := sandbox.Start(ctx, "sh", []string{"-c", "sleep 10"}, "", io.Discard)
				if err != nil {
					t.Fatal(err)
				}
				cancel()
				if code, err := wait(); code != -1 || !errors.Is(err, context.Canceled) {
					t.Fatalf("wait after cancellation: exit code %d, %v", code, err)
				}
			})
			t.Run("network", func(t *testing.T) {
				if _, err := exec.LookPath("nc"); err != nil {
					t.Skip("nc unavailable")
				}
				listener, err := net.Listen("tcp4", "127.0.0.1:0")
				if err != nil {
					t.Skipf("local listener unavailable: %v", err)
				}
				defer listener.Close()
				_, port, _ := net.SplitHostPort(listener.Addr().String())
				out, code := run(`nc -z -w 1 127.0.0.1 "$1"`, port)
				if code == 0 || strings.Contains(out, "not found") {
					t.Fatalf("unexpected network check: %q, exit code %d", out, code)
				}
			})
		})
	}
}
