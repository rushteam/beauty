package shelltool_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/rushteam/beauty/contrib/llm/agent/shelltool"
)

var sandboxUnavailable = errors.New("sandbox unavailable")

type unavailableSandbox struct{}

func (unavailableSandbox) Start(context.Context, string, []string, string, io.Writer) (func() (int, error), error) {
	return nil, sandboxUnavailable
}

type stubSandbox func(context.Context, io.Writer) (int, error)

func (s stubSandbox) Start(ctx context.Context, _ string, _ []string, _ string, output io.Writer) (func() (int, error), error) {
	return func() (int, error) { return s(ctx, output) }, nil
}

func TestSandboxWaitResult(t *testing.T) {
	cfg := shelltool.Config{Sandbox: stubSandbox(func(_ context.Context, output io.Writer) (int, error) {
		_, err := io.WriteString(output, "sandbox output")
		return 7, err
	})}
	raw, err := shelltool.New(cfg).Call(context.Background(), []byte(`{"command":"exit 0"}`))
	if err != nil {
		t.Fatal(err)
	}
	var result shelltool.Result
	if err := json.Unmarshal([]byte(raw), &result); err != nil || result.ExitCode != 7 || result.Output != "sandbox output" {
		t.Fatalf("foreground result: %s, %v", raw, err)
	}
	jobs := shelltool.NewJobs(shelltool.JobsConfig{Config: cfg})
	defer jobs.Close()
	id, err := jobs.Start("exit 0")
	if err != nil {
		t.Fatal(err)
	}
	job, err := jobs.Wait(context.Background(), id, 0)
	if err != nil || job.Status != shelltool.JobExited || job.ExitCode == nil || *job.ExitCode != 7 || job.Output != result.Output {
		t.Fatalf("background result: %+v, %v", job, err)
	}
}

type pendingStartSandbox struct {
	entered chan struct{}
}

func (s pendingStartSandbox) Start(ctx context.Context, _ string, _ []string, _ string, _ io.Writer) (func() (int, error), error) {
	close(s.entered)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestCloseCancelsSandboxStartup(t *testing.T) {
	entered := make(chan struct{})
	cfg := shelltool.Config{Sandbox: pendingStartSandbox{entered: entered}}
	jobs := shelltool.NewJobs(shelltool.JobsConfig{Config: cfg})
	started := make(chan error, 1)
	go func() {
		_, err := jobs.Start("exit 0")
		started <- err
	}()
	<-entered

	closed := make(chan error, 1)
	go func() { closed <- jobs.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not cancel the sandbox startup")
	}
	if err := <-started; !errors.Is(err, context.Canceled) {
		t.Fatalf("Start returned %v", err)
	}
}

func TestSandboxFailureDoesNotRunOnHost(t *testing.T) {
	cfg := shelltool.Config{Sandbox: unavailableSandbox{}}
	tool := shelltool.New(cfg)
	if _, err := tool.Call(context.Background(), []byte(`{"command":"printf unexpected"}`)); !errors.Is(err, sandboxUnavailable) {
		t.Fatalf("foreground returned %v", err)
	}
	jobs := shelltool.NewJobs(shelltool.JobsConfig{Config: cfg})
	defer jobs.Close()
	if _, err := jobs.Start("printf unexpected"); !errors.Is(err, sandboxUnavailable) {
		t.Fatalf("background returned %v", err)
	}
}
