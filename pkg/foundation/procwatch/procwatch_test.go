//go:build unix

package procwatch_test

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rushteam/beauty/pkg/foundation/procwatch"
)

func sh(script string) func(context.Context) *exec.Cmd {
	return func(ctx context.Context) *exec.Cmd {
		return exec.CommandContext(ctx, "sh", "-c", script)
	}
}

func TestRunSuccessKeepsTail(t *testing.T) {
	tail, err := procwatch.Run(context.Background(), sh(`for i in 1 2 3 4 5; do echo line$i; done`), procwatch.Options{Stage: "s", TailLines: 2})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if tail != "line4\nline5" {
		t.Fatalf("tail = %q", tail)
	}
}

func TestRunExitErrorIsNotStopped(t *testing.T) {
	_, err := procwatch.Run(context.Background(), sh(`echo boom; exit 3`), procwatch.Options{Stage: "s"})
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 {
		t.Fatalf("want exit 3, got %v", err)
	}
	if procwatch.Stopped(err) {
		t.Fatal("普通失败不应判定为 Stopped")
	}
}

func TestRunStall(t *testing.T) {
	start := time.Now()
	_, err := procwatch.Run(context.Background(), sh(`echo hi; sleep 30`), procwatch.Options{Stage: "clone", Stall: 200 * time.Millisecond})
	var stopped *procwatch.StoppedError
	if !errors.As(err, &stopped) || stopped.Reason != procwatch.ReasonStalled {
		t.Fatalf("want stalled, got %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("卡死检测太慢: %s", d)
	}
}

func TestRunOutputResetsStall(t *testing.T) {
	_, err := procwatch.Run(context.Background(), sh(`for i in 1 2 3 4 5 6; do echo $i; sleep 0.1; done`), procwatch.Options{Stall: 400 * time.Millisecond})
	if err != nil {
		t.Fatalf("持续输出不应判定卡死: %v", err)
	}
}

func TestRunTimeout(t *testing.T) {
	_, err := procwatch.Run(context.Background(), sh(`while true; do echo tick; sleep 0.05; done`), procwatch.Options{Timeout: 300 * time.Millisecond, Stall: time.Second})
	var stopped *procwatch.StoppedError
	if !errors.As(err, &stopped) || stopped.Reason != procwatch.ReasonTimeout || stopped.Limit != 300*time.Millisecond {
		t.Fatalf("want timeout, got %v", err)
	}
}

func TestRunCallerDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := procwatch.Run(ctx, sh(`sleep 30`), procwatch.Options{})
	var stopped *procwatch.StoppedError
	if !errors.As(err, &stopped) || stopped.Reason != procwatch.ReasonDeadline {
		t.Fatalf("want deadline, got %v", err)
	}
}

func TestRunCallerCancelKeepsCause(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	_, err := procwatch.Run(ctx, sh(`sleep 30`), procwatch.Options{})
	if !errors.Is(err, context.Canceled) || procwatch.Stopped(err) {
		t.Fatalf("want canceled (not stopped), got %v", err)
	}
}

func TestRunKillsProcessGroup(t *testing.T) {
	start := time.Now()
	// 后台子进程继承 stdout;只杀 sh 本身会让 Wait 等满 WaitDelay。
	_, err := procwatch.Run(context.Background(), sh(`sleep 30 & sleep 30`), procwatch.Options{Timeout: 200 * time.Millisecond, WaitDelay: 10 * time.Second})
	if !procwatch.Stopped(err) {
		t.Fatalf("want stopped, got %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("子进程未随进程组终止,耗时 %s", d)
	}
}

func TestRedactAndRedraw(t *testing.T) {
	var lines []string
	tail, err := procwatch.RunWriter(context.Background(), func(_ context.Context, w io.Writer) error {
		io.WriteString(w, "clone https://tok@host/r\n")
		io.WriteString(w, "Receiving 10%\rReceiving 50%\rReceiving 100%, done.\n")
		io.WriteString(w, "a\r\nb\r\n")
		return nil
	}, procwatch.Options{
		Redact: func(s string) string { return strings.ReplaceAll(s, "tok@", "***@") },
		OnLine: func(s string) { lines = append(lines, s) },
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "clone https://***@host/r\nReceiving 100%, done.\na\nb"
	if tail != want {
		t.Fatalf("tail = %q, want %q", tail, want)
	}
	if len(lines) != 6 {
		t.Fatalf("OnLine 应收到每一行, got %q", lines)
	}
}

func TestObserverEvents(t *testing.T) {
	var mu sync.Mutex
	var kinds []procwatch.Kind
	ctx := procwatch.WithObserver(context.Background(), func(ev procwatch.Event) {
		mu.Lock()
		defer mu.Unlock()
		if ev.Stage != "build" {
			t.Errorf("stage = %q", ev.Stage)
		}
		kinds = append(kinds, ev.Kind)
		if ev.Kind == procwatch.Failed && ev.Err == nil {
			t.Error("Failed 事件应带 Err")
		}
	})
	_, _ = procwatch.Run(ctx, sh(`echo a; echo b; exit 1`), procwatch.Options{Stage: "build", ProgressEvery: time.Nanosecond})
	mu.Lock()
	defer mu.Unlock()
	if n := len(kinds); n < 3 || kinds[0] != procwatch.Started || kinds[n-1] != procwatch.Failed || kinds[1] != procwatch.Progress {
		t.Fatalf("events = %v", kinds)
	}
}
