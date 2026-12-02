//go:build unix

package shelltool

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func newTestJobs(t *testing.T, cfg JobsConfig) *Jobs {
	t.Helper()
	j := NewJobs(cfg)
	t.Cleanup(func() { _ = j.Close() })
	return j
}

func TestJobs_StartWaitPoll(t *testing.T) {
	j := newTestJobs(t, JobsConfig{})
	id, err := j.Start("echo hello; sleep 0.2; echo bye; exit 3")
	if err != nil {
		t.Fatal(err)
	}
	st, err := j.Wait(context.Background(), id, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if st.Status != JobExited || st.ExitCode == nil || *st.ExitCode != 3 || st.TimedOut {
		t.Fatalf("status = %+v", st)
	}
	if st.Output != "hello\nbye\n" {
		t.Fatalf("output = %q", st.Output)
	}
	// 输出已被读走,再次 poll 没有新内容;tail 仍能看到
	if st, _ := j.Poll(id); st.Output != "" {
		t.Fatalf("second poll output = %q", st.Output)
	}
	if st, _ := j.Tail(id, 4); st.Output != "bye\n" {
		t.Fatalf("tail = %q", st.Output)
	}
}

func TestJobs_WaitTimeoutKeepsRunning(t *testing.T) {
	j := newTestJobs(t, JobsConfig{MaxWait: 100 * time.Millisecond})
	id, _ := j.Start("echo started; sleep 30")
	st, err := j.Wait(context.Background(), id, time.Hour) // 超过 MaxWait 时按 MaxWait
	if err != nil {
		t.Fatal(err)
	}
	if !st.TimedOut || st.Status != JobRunning {
		t.Fatalf("status = %+v", st)
	}
}

func TestJobs_KillTerminatesProcessGroup(t *testing.T) {
	j := newTestJobs(t, JobsConfig{})
	// 子 shell 派生的 sleep 在同一进程组,kill 后 Wait 不应被它持有的管道卡住
	id, _ := j.Start("sleep 30 & sleep 30; wait")
	begin := time.Now()
	st, err := j.Kill(id)
	if err != nil {
		t.Fatal(err)
	}
	if st.Status != JobKilled || st.ExitCode != nil {
		t.Fatalf("status = %+v", st)
	}
	if d := time.Since(begin); d > waitDelay {
		t.Fatalf("kill took %s; child processes probably survived", d)
	}
}

func TestJobs_MaxRuntime(t *testing.T) {
	j := newTestJobs(t, JobsConfig{MaxRuntime: 100 * time.Millisecond})
	id, _ := j.Start("sleep 30")
	st, _ := j.Wait(context.Background(), id, 5*time.Second)
	if st.Status != JobTimeout {
		t.Fatalf("status = %+v", st)
	}
}

func TestJobs_MaxJobsAndClose(t *testing.T) {
	j := NewJobs(JobsConfig{MaxJobs: 2})
	a, _ := j.Start("sleep 30")
	if _, err := j.Start("sleep 30"); err != nil {
		t.Fatal(err)
	}
	if _, err := j.Start("sleep 30"); err == nil || !strings.Contains(err.Error(), "too many") {
		t.Fatalf("third start err = %v", err)
	}
	_ = j.Close()
	for _, st := range j.List() {
		if st.Status != JobKilled {
			t.Fatalf("after Close: %+v", st)
		}
	}
	if _, err := j.Start("true"); err == nil {
		t.Fatal("start after Close should fail")
	}
	if st, _ := j.Poll(a); st.Status != JobKilled {
		t.Fatalf("poll after close = %+v", st)
	}
}

func TestJobs_PolicyAndUnknownJob(t *testing.T) {
	p, _ := NewPolicy(PolicyConfig{DenyList: []string{`^rm\b`}})
	j := newTestJobs(t, JobsConfig{Config: Config{Policy: p}})
	if _, err := j.Start("echo ok && rm -rf x"); err == nil {
		t.Fatal("denied command should not start")
	}
	if _, err := j.Poll("job_404"); err == nil {
		t.Fatal("unknown job should error")
	}
}

func TestJobs_PollIncrementalWithLimits(t *testing.T) {
	j := newTestJobs(t, JobsConfig{Config: Config{MaxOutput: 4}, BufferBytes: 8})
	id, _ := j.Start("printf 0123456789")
	st, _ := j.Wait(context.Background(), id, 5*time.Second)
	// 缓冲只留最近 8 字节:前 2 字节被淘汰;单次最多读 4 字节
	if st.Output != "2345" || st.Dropped != 2 || !st.More {
		t.Fatalf("first poll = %+v", st)
	}
	st, _ = j.Poll(id)
	if st.Output != "6789" || st.Dropped != 0 || st.More {
		t.Fatalf("second poll = %+v", st)
	}
}

func TestJobs_EvictFinished(t *testing.T) {
	j := newTestJobs(t, JobsConfig{KeepFinished: 1})
	first, _ := j.Start("true")
	_, _ = j.Wait(context.Background(), first, 5*time.Second)
	second, _ := j.Start("true")
	_, _ = j.Wait(context.Background(), second, 5*time.Second)
	_, _ = j.Start("sleep 30")
	if _, err := j.Poll(first); err == nil {
		t.Fatal("oldest finished job should be evicted")
	}
	if len(j.List()) != 2 {
		t.Fatalf("jobs = %+v", j.List())
	}
}

func TestJobs_Tools(t *testing.T) {
	j := newTestJobs(t, JobsConfig{})
	tools := map[string]func(context.Context, json.RawMessage) (string, error){}
	for _, tl := range j.Tools() {
		tools[tl.Def.Name] = tl.Call
	}
	out, err := tools["shell_start"](context.Background(), json.RawMessage(`{"command":"echo via-tool"}`))
	if err != nil {
		t.Fatal(err)
	}
	var started struct {
		ID string `json:"job_id"`
	}
	_ = json.Unmarshal([]byte(out), &started)
	out, err = tools["shell_wait"](context.Background(), json.RawMessage(`{"job_id":"`+started.ID+`","timeout_seconds":5}`))
	if err != nil {
		t.Fatal(err)
	}
	var st JobStatus
	_ = json.Unmarshal([]byte(out), &st)
	if st.Status != JobExited || st.Output != "via-tool\n" {
		t.Fatalf("wait = %s", out)
	}
	out, _ = tools["shell_list"](context.Background(), nil)
	if !strings.Contains(out, started.ID) {
		t.Fatalf("list = %s", out)
	}
}
