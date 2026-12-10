package patchtool_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/llm/agent/agenttest"
	"github.com/rushteam/beauty/contrib/llm/agent/patchtool"
	"github.com/rushteam/beauty/contrib/llm/agent/shelltool"
)

func TestWorkspaceSerialGroupSharedWithShell(t *testing.T) {
	dir := t.TempDir()
	patch, err := patchtool.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	shell := shelltool.New(shelltool.Config{WorkDir: dir})
	if patch.SerialGroup == "" || shell.SerialGroup != patch.SerialGroup {
		t.Fatalf("shell serial group %q and patch serial group %q should match", shell.SerialGroup, patch.SerialGroup)
	}
}

func TestApprovalPreviewAndApply(t *testing.T) {
	for _, stale := range []bool{false, true} {
		name := "approved"
		if stale {
			name = "changed before continue"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			edit := filepath.Join(dir, "edit.txt")
			deleted := filepath.Join(dir, "delete.txt")
			created := filepath.Join(dir, "create.txt")
			if err := os.WriteFile(edit, []byte("before\n"), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(deleted, []byte("delete me"), 0o600); err != nil {
				t.Fatal(err)
			}
			tool, err := patchtool.New(dir)
			if err != nil {
				t.Fatal(err)
			}
			turns := agenttest.NewResponseBuilder().
				AddToolCall("p1", "apply_patch", `{"files":[{"path":"create.txt","before":null,"after":"new\n"},{"path":"edit.txt","before":"before\n","after":"after\n"},{"path":"delete.txt","before":"delete me","after":null}]}`).
				NewTurn().AddText("done").Build()
			r := agenttest.NewRunner(turns, tool)
			r.Store = agent.NewMemoryCheckpointStore()
			r.ValidateToolArgs = true
			out := agent.CollectOutcome(r.Run(ctx, llm.Request{}))
			if !out.IsPaused() || len(out.Requirements) != 1 {
				t.Fatalf("want patch approval, got %+v", out)
			}
			preview := out.Requirements[0].Preview
			if !strings.Contains(preview, "-before\n+after\n") || !strings.Contains(preview, "--- /dev/null") {
				t.Fatalf("unexpected preview: %q", preview)
			}
			ui, err := r.LoadUIEvents(ctx, out.RunID)
			if err != nil || len(ui) == 0 || len(ui[len(ui)-1].Requirements) != 1 || ui[len(ui)-1].Requirements[0].Preview != preview {
				t.Fatalf("preview missing from UI events: %v, %v", ui, err)
			}
			if _, err := os.Stat(created); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("preflight wrote a file: %v", err)
			}
			if stale {
				if err := os.WriteFile(edit, []byte("external\n"), 0o750); err != nil {
					t.Fatal(err)
				}
			}
			out = agent.CollectOutcome(r.Continue(ctx, out.RunID, []agent.Resolution{{ID: "p1", Approved: true}}))
			if !out.IsDone() {
				t.Fatalf("continue: %+v", out)
			}
			body, err := os.ReadFile(edit)
			if stale {
				if err != nil || string(body) != "external\n" {
					t.Fatalf("stale patch overwrote file: %q, %v", body, err)
				}
				if _, err := os.Stat(created); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("stale patch applied another file: %v", err)
				}
				if _, err := os.Stat(deleted); err != nil {
					t.Fatal(err)
				}
				return
			}
			if err != nil || string(body) != "after\n" {
				t.Fatalf("edit contents: %q, %v", body, err)
			}
			info, err := os.Stat(edit)
			if err != nil || info.Mode().Perm() != 0o750 {
				t.Fatalf("edit mode: %v, %v", info, err)
			}
			body, err = os.ReadFile(created)
			if err != nil || string(body) != "new\n" {
				t.Fatalf("create contents: %q, %v", body, err)
			}
			if _, err := os.Stat(deleted); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("delete returned %v", err)
			}
		})
	}
}

func TestPatchPaths(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "linked")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	tool, err := patchtool.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range []string{
		`{"files":[{"path":"../outside","before":null,"after":"test"}]}`,
		`{"files":[{"path":"linked/file","before":null,"after":"test"}]}`,
		`{"files":[{"path":"linked","before":"","after":"test"}]}`,
		`{"files":[{"path":"missing-before","after":"test"}]}`,
	} {
		if _, err := tool.ApprovalPreview(context.Background(), []byte(args)); err == nil {
			t.Errorf("invalid patch got a preview: %s", args)
		}
		if _, err := tool.Call(context.Background(), []byte(args)); err == nil {
			t.Errorf("invalid patch ran: %s", args)
		}
	}
}
