package shelltool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
)

const (
	defaultMaxJobs      = 8
	defaultBufferBytes  = 1 << 20
	defaultMaxWait      = 25 * time.Second
	defaultKeepFinished = 32
	defaultTailBytes    = 4096
	waitDelay           = 2 * time.Second
)

// 任务状态。
const (
	JobRunning = "running"
	JobExited  = "exited"  // 自行结束,见 exit_code
	JobKilled  = "killed"  // 被 shell_kill 或 Jobs.Close 终止
	JobTimeout = "timeout" // 超过 MaxRuntime 被终止
	JobFailed  = "failed"  // 启动失败或等待出错
)

// JobsConfig 配置后台任务。Config 中的 Shell/ShellArgs/WorkDir/Policy/Permission 与 shell 工具含义相同;
// MaxOutput 是 shell_poll/shell_wait 单次返回的最大字节数;Timeout 不使用(用 MaxRuntime)。
type JobsConfig struct {
	Config
	MaxJobs      int           // 同时运行的任务上限,默认 8
	BufferBytes  int           // 每个任务保留的最近输出字节数,默认 1 MiB
	MaxWait      time.Duration // shell_wait 单次最长阻塞时间,默认 25s
	MaxRuntime   time.Duration // 单个任务最长运行时间,0 表示不限
	KeepFinished int           // 保留的已结束任务记录数,默认 32,超出时丢弃最早结束的
}

// Jobs 管理后台 shell 任务:shell_start 立即返回任务 ID,之后用 shell_poll/shell_tail/shell_wait
// 查看输出、shell_kill 终止、shell_list 列出。任务跨工具调用和多轮对话存活,Close 时全部终止;
// 进程不跨重启保留。每个 agent(或会话)应持有独立的 Jobs,任务只对创建它的实例可见。
//
// 任务以独立进程组启动(Unix),终止时连同它派生的子进程一起结束。
type Jobs struct {
	cfg       JobsConfig
	shell     string
	shellArgs []string
	base      context.Context
	cancel    context.CancelFunc

	mu     sync.Mutex
	jobs   map[string]*job
	order  []string
	seq    int
	closed bool
	wg     sync.WaitGroup
}

type job struct {
	id      string
	command string
	started time.Time
	out     *outputBuffer
	cancel  context.CancelFunc
	done    chan struct{}

	// 以下字段在 done 关闭前写入一次,之后只读。
	ended    time.Time
	state    string
	exitCode int
	errMsg   string

	// killed 由 Jobs.mu 保护;cursor 是 shell_poll 的读取位置,同样由 Jobs.mu 保护。
	killed bool
	cursor int64
}

// NewJobs 创建任务管理器。用完调用 Close 终止仍在运行的任务。
func NewJobs(cfg JobsConfig) *Jobs {
	if cfg.MaxJobs <= 0 {
		cfg.MaxJobs = defaultMaxJobs
	}
	if cfg.BufferBytes <= 0 {
		cfg.BufferBytes = defaultBufferBytes
	}
	if cfg.MaxWait <= 0 {
		cfg.MaxWait = defaultMaxWait
	}
	if cfg.KeepFinished <= 0 {
		cfg.KeepFinished = defaultKeepFinished
	}
	if cfg.MaxOutput <= 0 {
		cfg.MaxOutput = defaultMaxOutput
	}
	shell, args := cfg.shellCommand()
	base, cancel := context.WithCancel(context.Background())
	return &Jobs{cfg: cfg, shell: shell, shellArgs: args, base: base, cancel: cancel, jobs: map[string]*job{}}
}

// Close 终止所有运行中的任务并等待其退出。可重复调用。
func (j *Jobs) Close() error {
	j.mu.Lock()
	j.closed = true
	for _, jb := range j.jobs {
		if !isDone(jb) {
			jb.killed = true
		}
	}
	j.mu.Unlock()
	j.cancel()
	j.wg.Wait()
	return nil
}

// Start 启动一个后台任务并返回其 ID。命令先经过 Policy 预检。
func (j *Jobs) Start(command string) (string, error) {
	command, err := j.cfg.checkCommand(command)
	if err != nil {
		return "", err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return "", errors.New("shelltool: jobs closed")
	}
	running := 0
	for _, jb := range j.jobs {
		if !isDone(jb) {
			running++
		}
	}
	if running >= j.cfg.MaxJobs {
		return "", fmt.Errorf("shelltool: too many running jobs (limit %d); wait for or kill one first", j.cfg.MaxJobs)
	}

	var (
		ctx    context.Context
		cancel context.CancelFunc
	)
	if j.cfg.MaxRuntime > 0 {
		ctx, cancel = context.WithTimeout(j.base, j.cfg.MaxRuntime)
	} else {
		ctx, cancel = context.WithCancel(j.base)
	}
	j.seq++
	jb := &job{
		id:      "job_" + strconv.Itoa(j.seq),
		command: command,
		started: time.Now(),
		out:     newOutputBuffer(j.cfg.BufferBytes),
		cancel:  cancel,
		done:    make(chan struct{}),
	}
	cmd := exec.CommandContext(ctx, j.shell, append(slices.Clone(j.shellArgs), command)...)
	cmd.Dir = j.cfg.WorkDir
	cmd.Stdout = jb.out
	cmd.Stderr = jb.out
	cmd.WaitDelay = waitDelay
	setProcessGroup(cmd)
	cmd.Cancel = func() error { return killProcessGroup(cmd) }
	if err := cmd.Start(); err != nil {
		cancel()
		return "", fmt.Errorf("shelltool: start: %w", err)
	}

	j.jobs[jb.id] = jb
	j.order = append(j.order, jb.id)
	j.evictFinishedLocked()
	j.wg.Add(1)
	go j.wait(ctx, jb, cmd)
	return jb.id, nil
}

func (j *Jobs) wait(ctx context.Context, jb *job, cmd *exec.Cmd) {
	defer j.wg.Done()
	err := cmd.Wait()
	j.mu.Lock()
	killed := jb.killed
	j.mu.Unlock()
	jb.ended = time.Now()
	jb.exitCode = -1
	var exitErr *exec.ExitError
	switch {
	case killed:
		jb.state = JobKilled
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		jb.state = JobTimeout
	case err == nil:
		jb.state, jb.exitCode = JobExited, 0
	case errors.As(err, &exitErr) && exitErr.ExitCode() >= 0:
		jb.state, jb.exitCode = JobExited, exitErr.ExitCode()
	default:
		jb.state, jb.errMsg = JobFailed, err.Error()
	}
	jb.cancel()
	close(jb.done)
}

// evictFinishedLocked 已结束的任务超过 KeepFinished 时丢弃最早创建的。调用方持有 j.mu。
func (j *Jobs) evictFinishedLocked() {
	finished := 0
	for _, id := range j.order {
		if isDone(j.jobs[id]) {
			finished++
		}
	}
	for i := 0; finished > j.cfg.KeepFinished && i < len(j.order); {
		id := j.order[i]
		if !isDone(j.jobs[id]) {
			i++
			continue
		}
		delete(j.jobs, id)
		j.order = slices.Delete(j.order, i, i+1)
		finished--
	}
}

func isDone(jb *job) bool {
	select {
	case <-jb.done:
		return true
	default:
		return false
	}
}

func (j *Jobs) get(id string) (*job, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	jb, ok := j.jobs[id]
	if !ok {
		return nil, fmt.Errorf("shelltool: unknown job %q", id)
	}
	return jb, nil
}

// JobStatus 是任务状态与输出片段,各工具以 JSON 返回。
type JobStatus struct {
	ID        string `json:"job_id"`
	Command   string `json:"command"`
	Status    string `json:"status"`
	ExitCode  *int   `json:"exit_code,omitempty"`
	Error     string `json:"error,omitempty"`
	ElapsedMS int64  `json:"elapsed_ms"`
	Output    string `json:"output,omitempty"`
	// Dropped 是自上次读取以来已被缓冲区淘汰、读不到的字节数。
	Dropped int64 `json:"dropped_bytes,omitempty"`
	// More 表示还有未读输出,继续 shell_poll 读取。
	More     bool `json:"more,omitempty"`
	TimedOut bool `json:"timed_out,omitempty"`
}

func (jb *job) status() JobStatus {
	st := JobStatus{ID: jb.id, Command: jb.command, Status: JobRunning}
	end := time.Now()
	if isDone(jb) {
		end = jb.ended
		st.Status = jb.state
		st.Error = jb.errMsg
		if jb.exitCode >= 0 {
			code := jb.exitCode
			st.ExitCode = &code
		}
	}
	st.ElapsedMS = end.Sub(jb.started).Milliseconds()
	return st
}

// Poll 返回任务状态及自上次 Poll 以来的新输出(单次最多 MaxOutput 字节)。
func (j *Jobs) Poll(id string) (JobStatus, error) {
	jb, err := j.get(id)
	if err != nil {
		return JobStatus{}, err
	}
	st := jb.status()
	j.mu.Lock()
	defer j.mu.Unlock()
	data, next, dropped, more := jb.out.readFrom(jb.cursor, j.cfg.MaxOutput)
	jb.cursor = next
	st.Output, st.Dropped, st.More = string(data), dropped, more
	return st, nil
}

// Tail 返回任务状态及最近 n 字节输出,不移动 Poll 的读取位置。
func (j *Jobs) Tail(id string, n int) (JobStatus, error) {
	jb, err := j.get(id)
	if err != nil {
		return JobStatus{}, err
	}
	if n <= 0 {
		n = defaultTailBytes
	}
	st := jb.status()
	st.Output = string(jb.out.tail(min(n, j.cfg.MaxOutput)))
	return st, nil
}

// Wait 阻塞直到任务结束、等满 timeout(不超过 MaxWait)或 ctx 取消,再返回同 Poll 的结果。
func (j *Jobs) Wait(ctx context.Context, id string, timeout time.Duration) (JobStatus, error) {
	jb, err := j.get(id)
	if err != nil {
		return JobStatus{}, err
	}
	if timeout <= 0 || timeout > j.cfg.MaxWait {
		timeout = j.cfg.MaxWait
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	timedOut := false
	select {
	case <-jb.done:
	case <-timer.C:
		timedOut = true
	case <-ctx.Done():
		return JobStatus{}, ctx.Err()
	}
	st, err := j.Poll(id)
	st.TimedOut = timedOut
	return st, err
}

// Kill 终止任务(连同其子进程)并等待退出。任务已结束时直接返回其状态。
func (j *Jobs) Kill(id string) (JobStatus, error) {
	jb, err := j.get(id)
	if err != nil {
		return JobStatus{}, err
	}
	j.mu.Lock()
	if !isDone(jb) {
		jb.killed = true
	}
	j.mu.Unlock()
	jb.cancel()
	<-jb.done
	return j.Poll(id)
}

// List 返回全部任务(按创建顺序)的状态,不含输出。
func (j *Jobs) List() []JobStatus {
	j.mu.Lock()
	jobs := make([]*job, 0, len(j.order))
	for _, id := range j.order {
		jobs = append(jobs, j.jobs[id])
	}
	j.mu.Unlock()
	out := make([]JobStatus, len(jobs))
	for i, jb := range jobs {
		out[i] = jb.status()
	}
	return out
}

// Tools 返回 shell_start/shell_poll/shell_tail/shell_wait/shell_kill/shell_list。
// shell_start 使用 Config.Permission(默认 PermitAsk);其余只操作本实例启动的任务,为 PermitAllow。
func (j *Jobs) Tools() []agent.Tool {
	idOnly := json.RawMessage(`{"type":"object","properties":{"job_id":{"type":"string"}},"required":["job_id"],"additionalProperties":false}`)
	return []agent.Tool{
		{
			Def: llm.ToolDef{
				Name:        "shell_start",
				Description: "在后台启动 shell 命令并立即返回 job_id,适合构建、测试、开发服务器等耗时命令。之后用 shell_poll/shell_wait 查看输出。",
				Parameters:  toolParameters,
			},
			Permission: j.cfg.effectivePermission(),
			Call: func(_ context.Context, args json.RawMessage) (string, error) {
				var in shellInput
				if err := decode(args, &in); err != nil {
					return "", err
				}
				id, err := j.Start(in.Command)
				if err != nil {
					return "", err
				}
				return marshal(map[string]string{"job_id": id, "status": JobRunning})
			},
		},
		{
			Def: llm.ToolDef{
				Name:        "shell_poll",
				Description: "查看后台任务状态,并返回自上次 shell_poll 以来的新输出;more=true 时继续调用读取剩余输出。",
				Parameters:  idOnly,
			},
			Call: func(_ context.Context, args json.RawMessage) (string, error) {
				var in struct {
					ID string `json:"job_id"`
				}
				if err := decode(args, &in); err != nil {
					return "", err
				}
				return marshalStatus(j.Poll(in.ID))
			},
		},
		{
			Def: llm.ToolDef{
				Name:        "shell_tail",
				Description: "查看后台任务状态与最近一段输出,不影响 shell_poll 的读取位置。",
				Parameters: json.RawMessage(fmt.Sprintf(`{"type":"object","properties":{"job_id":{"type":"string"},"bytes":{"type":"integer","minimum":1,"maximum":%d,"description":"返回最近多少字节,默认 %d"}},"required":["job_id"],"additionalProperties":false}`,
					j.cfg.MaxOutput, defaultTailBytes)),
			},
			Call: func(_ context.Context, args json.RawMessage) (string, error) {
				var in struct {
					ID    string `json:"job_id"`
					Bytes int    `json:"bytes"`
				}
				if err := decode(args, &in); err != nil {
					return "", err
				}
				return marshalStatus(j.Tail(in.ID, in.Bytes))
			},
		},
		{
			Def: llm.ToolDef{
				Name:        "shell_wait",
				Description: fmt.Sprintf("等待后台任务结束,最多等 timeout_seconds 秒(上限 %d);超时返回 timed_out=true,任务继续运行。返回内容同 shell_poll。", int(j.cfg.MaxWait/time.Second)),
				Parameters: json.RawMessage(fmt.Sprintf(`{"type":"object","properties":{"job_id":{"type":"string"},"timeout_seconds":{"type":"integer","minimum":1,"maximum":%d}},"required":["job_id"],"additionalProperties":false}`,
					int(j.cfg.MaxWait/time.Second))),
			},
			Call: func(ctx context.Context, args json.RawMessage) (string, error) {
				var in struct {
					ID      string `json:"job_id"`
					Timeout int    `json:"timeout_seconds"`
				}
				if err := decode(args, &in); err != nil {
					return "", err
				}
				return marshalStatus(j.Wait(ctx, in.ID, time.Duration(in.Timeout)*time.Second))
			},
		},
		{
			Def: llm.ToolDef{
				Name:        "shell_kill",
				Description: "终止后台任务及其子进程,返回最终状态和未读输出。",
				Parameters:  idOnly,
			},
			Call: func(_ context.Context, args json.RawMessage) (string, error) {
				var in struct {
					ID string `json:"job_id"`
				}
				if err := decode(args, &in); err != nil {
					return "", err
				}
				return marshalStatus(j.Kill(in.ID))
			},
		},
		{
			Def: llm.ToolDef{
				Name:        "shell_list",
				Description: "列出后台任务及其状态。",
				Parameters:  json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
			},
			Call: func(context.Context, json.RawMessage) (string, error) {
				return marshal(map[string]any{"jobs": j.List()})
			},
		},
	}
}

func decode(args json.RawMessage, v any) error {
	if len(args) == 0 || string(args) == "null" {
		return nil
	}
	if err := json.Unmarshal(args, v); err != nil {
		return fmt.Errorf("shelltool: unmarshal args: %w", err)
	}
	return nil
}

func marshal(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("shelltool: marshal result: %w", err)
	}
	return string(b), nil
}

func marshalStatus(st JobStatus, err error) (string, error) {
	if err != nil {
		return "", err
	}
	return marshal(st)
}

// outputBuffer 并发安全地保留最近 max 字节输出,并记录累计写入量,供按偏移增量读取。
type outputBuffer struct {
	mu    sync.Mutex
	max   int
	data  []byte
	total int64
}

func newOutputBuffer(max int) *outputBuffer {
	return &outputBuffer{max: max}
}

func (b *outputBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.total += int64(len(p))
	if len(p) >= b.max {
		b.data = append(b.data[:0], p[len(p)-b.max:]...)
		return len(p), nil
	}
	b.data = append(b.data, p...)
	if over := len(b.data) - b.max; over > 0 {
		if cap(b.data) > 2*b.max {
			b.data = append(make([]byte, 0, b.max), b.data[over:]...)
		} else {
			b.data = b.data[over:]
		}
	}
	return len(p), nil
}

// readFrom 返回从累计偏移 from 起最多 n 字节、下一个偏移、因淘汰而跳过的字节数,以及是否还有剩余。
func (b *outputBuffer) readFrom(from int64, n int) (data []byte, next, dropped int64, more bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	start := b.total - int64(len(b.data))
	if from < start {
		dropped = start - from
		from = start
	}
	chunk := b.data[from-start:]
	if len(chunk) > n {
		chunk, more = chunk[:n], true
	}
	return append([]byte(nil), chunk...), from + int64(len(chunk)), dropped, more
}

func (b *outputBuffer) tail(n int) []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.data) > n {
		return append([]byte(nil), b.data[len(b.data)-n:]...)
	}
	return append([]byte(nil), b.data...)
}
