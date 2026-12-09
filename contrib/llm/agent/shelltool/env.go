package shelltool

import (
	"bufio"
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
)

// DefaultProbeCommands 是 Probe 默认探测的命令行工具。
var DefaultProbeCommands = []string{"git", "go", "node", "npm", "python3", "pip3", "docker", "kubectl", "make", "curl", "jq", "rg"}

// versionArgs 是不接受 --version 的命令的版本参数。
var versionArgs = map[string][]string{
	"go":      {"version"},
	"java":    {"-version"},
	"kubectl": {"version", "--client"},
	"ssh":     {"-V"},
}

// Environment 是 shell 工具所在主机的环境概况,用于告诉模型命令将在哪里执行。
type Environment struct {
	OS      string            `json:"os"`                // GOOS/GOARCH
	Release string            `json:"release,omitempty"` // 发行版/系统版本,如 "Ubuntu 24.04 LTS"、"macOS 15.1"
	Shell   string            `json:"shell"`
	WorkDir string            `json:"work_dir,omitempty"`
	Tools   map[string]string `json:"tools"`             // 已安装的命令 → 版本信息首行
	Missing []string          `json:"missing,omitempty"` // 未找到的命令
}

// ProbeConfig 配置 Probe。
type ProbeConfig struct {
	Shell    string        // 与 Config.Shell 一致,默认 "sh"
	WorkDir  string        // 默认当前进程工作目录
	Commands []string      // 要探测的命令,nil 用 DefaultProbeCommands
	Timeout  time.Duration // 单条版本命令超时,默认 2s
}

// Probe 探测操作系统、shell、工作目录与 Commands 中各命令的版本。命令并发探测,
// 不经 shell 直接执行,失败的命令记入 Missing;Probe 本身不返回错误。
func Probe(ctx context.Context, cfg ProbeConfig) Environment {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	cmds := cfg.Commands
	if cmds == nil {
		cmds = DefaultProbeCommands
	}
	shell := cfg.Shell
	if shell == "" {
		shell = defaultShell
	}
	if p, err := exec.LookPath(shell); err == nil && p != shell {
		shell = fmt.Sprintf("%s (%s)", shell, p)
	}
	wd := cfg.WorkDir
	if wd == "" {
		wd, _ = os.Getwd()
	}
	env := Environment{OS: runtime.GOOS + "/" + runtime.GOARCH, Shell: shell, WorkDir: wd, Tools: map[string]string{}}

	versions := make([]string, len(cmds))
	found := make([]bool, len(cmds))
	var wg sync.WaitGroup
	wg.Go(func() { env.Release = release(ctx, timeout) })
	for i, name := range cmds {
		wg.Go(func() { versions[i], found[i] = probeCommand(ctx, name, timeout) })
	}
	wg.Wait()
	for i, name := range cmds {
		if found[i] {
			env.Tools[name] = versions[i]
		} else {
			env.Missing = append(env.Missing, name)
		}
	}
	return env
}

func probeCommand(ctx context.Context, name string, timeout time.Duration) (string, bool) {
	path, err := exec.LookPath(name)
	if err != nil {
		return "", false
	}
	args, ok := versionArgs[name]
	if !ok {
		args = []string{"--version"}
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, _ := exec.CommandContext(cctx, path, args...).CombinedOutput()
	return firstLine(string(out)), true
}

// release 返回发行版/系统版本,取不到时为空。
func release(ctx context.Context, timeout time.Duration) string {
	switch runtime.GOOS {
	case "linux":
		f, err := os.Open("/etc/os-release")
		if err != nil {
			return ""
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			if v, ok := strings.CutPrefix(sc.Text(), "PRETTY_NAME="); ok {
				return strings.Trim(v, `"`)
			}
		}
	case "darwin":
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		if out, err := exec.CommandContext(cctx, "sw_vers", "-productVersion").Output(); err == nil {
			return "macOS " + strings.TrimSpace(string(out))
		}
	}
	return ""
}

func firstLine(s string) string {
	for line := range strings.Lines(s) {
		if line = strings.TrimSpace(line); line != "" {
			if utf8.RuneCountInString(line) > 100 {
				line = string([]rune(line)[:100]) + "…"
			}
			return line
		}
	}
	return ""
}

// Prompt 把环境渲染成可并入 system prompt 的说明。
func (e Environment) Prompt() string {
	var b strings.Builder
	b.WriteString("<environment>\n")
	fmt.Fprintf(&b, "操作系统: %s", e.OS)
	if e.Release != "" {
		fmt.Fprintf(&b, " (%s)", e.Release)
	}
	fmt.Fprintf(&b, "\nShell: %s\n", e.Shell)
	if e.WorkDir != "" {
		fmt.Fprintf(&b, "工作目录: %s\n", e.WorkDir)
	}
	if len(e.Tools) > 0 {
		b.WriteString("已安装命令:\n")
		for _, name := range slices.Sorted(maps.Keys(e.Tools)) {
			if v := e.Tools[name]; v != "" {
				fmt.Fprintf(&b, "- %s: %s\n", name, v)
			} else {
				fmt.Fprintf(&b, "- %s\n", name)
			}
		}
	}
	if len(e.Missing) > 0 {
		fmt.Fprintf(&b, "未安装: %s\n", strings.Join(e.Missing, ", "))
	}
	b.WriteString("</environment>\n编写 shell 命令时以上述环境为准(命令参数差异、路径风格),不要假设未安装的命令存在。")
	return b.String()
}

// EnvProvider 是把环境说明追加到 req.System 的 agent.ContextProvider。
// 首次 Invoking 时探测并缓存,之后复用;安装了新工具后调 Refresh 重新探测。
type EnvProvider struct {
	cfg ProbeConfig
	mu  sync.Mutex
	env *Environment
}

// NewEnvProvider 创建环境说明 provider,与 shell 工具一起挂到 Runner。
func NewEnvProvider(cfg ProbeConfig) *EnvProvider {
	return &EnvProvider{cfg: cfg}
}

// Environment 返回缓存的探测结果,尚未探测时先探测。
func (p *EnvProvider) Environment(ctx context.Context) Environment {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.env == nil {
		// 不随首个请求取消而得到残缺结果:探测有自己的超时。
		env := Probe(context.WithoutCancel(ctx), p.cfg)
		p.env = &env
	}
	return *p.env
}

// Refresh 丢弃缓存,下次 Invoking 重新探测。
func (p *EnvProvider) Refresh() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.env = nil
}

// Invoking 实现 agent.ContextProvider。
func (p *EnvProvider) Invoking(ctx context.Context, req *llm.Request) ([]llm.Message, []agent.Tool, error) {
	if req.System != "" {
		req.System += "\n\n"
	}
	req.System += p.Environment(ctx).Prompt()
	return nil, nil, nil
}

// Invoked 实现 agent.ContextProvider。
func (p *EnvProvider) Invoked(context.Context, *agent.RunOutcome) error { return nil }

var _ agent.ContextProvider = (*EnvProvider)(nil)
