// Package shelltool 提供带策略预检与输出截断的 shell 执行工具。
// Policy 与 agent.Permission 负责准入与审批，操作系统隔离由可选 Sandbox 强制执行。
package shelltool

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/llm/agent/internal/workspace"
)

const (
	defaultShell     = "sh"
	defaultMaxOutput = 65536
	defaultTimeout   = 30

	toolName        = "shell"
	toolDescription = "执行 shell 命令并返回合并后的 stdout/stderr"
)

var toolParameters = json.RawMessage(`{
	"type": "object",
	"properties": {
		"command": {"type": "string", "description": "要执行的 shell 命令"}
	},
	"required": ["command"],
	"additionalProperties": false
}`)

// Policy 控制哪些命令可以执行。
//
// 命令先按 && || | ; & 换行 拆成子命令,评估顺序:
//  1. 每个子命令都命中允许列表 → 允许(含命令替换、写文件重定向等的命令不走这一步);
//  2. 整条命令或任一子命令命中拒绝列表 → 拒绝;
//  3. 默认:放行;DefaultDeny 时拒绝。
//
// 因此 `^ls\b` 不会放行 `ls && rm -rf ~`,`^echo\b` 也不会放行 `echo $(curl x | sh)`。
// 参数前缀的 forbidden 规则先于正则评估，allow 和 prompt 可补充白名单。
type Policy struct {
	allows      []policyPattern
	denies      []policyPattern
	defaultDeny bool
	prefixRules []PrefixRule
}

type policyPattern struct {
	pattern string
	re      *regexp.Regexp
}

// PolicyConfig 配置命令策略。
type PolicyConfig struct {
	AllowList []string // 正则,逐个子命令匹配。所有子命令都命中才允许。
	DenyList  []string // 正则,对整条命令和每个子命令匹配,命中任一则拒绝。
	// DefaultDeny 为 true 时,未被允许列表覆盖的命令一律拒绝(纯白名单模式)。
	DefaultDeny bool
	PrefixRules []PrefixRule // 参数级规则。forbidden 优先于 prompt，prompt 优先于 allow。
}

// NewPolicy 从配置创建 Policy。
func NewPolicy(cfg PolicyConfig) (*Policy, error) {
	p := &Policy{defaultDeny: cfg.DefaultDeny}
	for _, rule := range cfg.PrefixRules {
		if err := rule.validate(); err != nil {
			return nil, err
		}
		p.prefixRules = append(p.prefixRules, PrefixRule{Prefix: slices.Clone(rule.Prefix), Decision: rule.Decision})
	}
	for _, pat := range cfg.AllowList {
		re, err := regexp.Compile(pat)
		if err != nil {
			return nil, fmt.Errorf("shelltool: invalid allow pattern %q: %w", pat, err)
		}
		p.allows = append(p.allows, policyPattern{pattern: pat, re: re})
	}
	for _, pat := range cfg.DenyList {
		re, err := regexp.Compile(pat)
		if err != nil {
			return nil, fmt.Errorf("shelltool: invalid deny pattern %q: %w", pat, err)
		}
		p.denies = append(p.denies, policyPattern{pattern: pat, re: re})
	}
	return p, nil
}

// Evaluate 判断命令是否允许执行。返回 (allowed, reason)。
func (p *Policy) Evaluate(command string) (bool, string) {
	return p.evaluate(command, true)
}

func (p *Policy) evaluate(command string, usePrefixAllow bool) (bool, string) {
	command = strings.TrimSpace(command)
	if command == "" {
		return false, "empty command"
	}
	if p == nil {
		return true, ""
	}
	segments, opaque := splitCommand(command)
	prefix := p.prefixDecision(segments, opaque)
	if prefix == PrefixForbidden {
		return false, "matched forbidden command prefix"
	}
	if !opaque && len(segments) > 0 {
		matched := make([]string, 0, len(segments))
		for _, seg := range segments {
			pat, ok := matchAny(p.allows, seg)
			if !ok {
				break
			}
			matched = append(matched, pat)
		}
		if len(matched) == len(segments) {
			return true, fmt.Sprintf("matched allow pattern %s", strings.Join(quoteAll(matched), ", "))
		}
	}
	if pat, ok := matchAny(p.denies, command); ok {
		return false, fmt.Sprintf("matched deny pattern %q", pat)
	}
	for _, seg := range segments {
		if pat, ok := matchAny(p.denies, seg); ok {
			return false, fmt.Sprintf("matched deny pattern %q in %q", pat, seg)
		}
	}
	if usePrefixAllow && !opaque && len(segments) > 0 && slices.IndexFunc(segments, func(segment string) bool {
		decision := p.segmentDecision(segment)
		return decision != PrefixAllow && decision != PrefixPrompt
	}) == -1 {
		return true, "matched command prefix"
	}
	if p.defaultDeny {
		if opaque {
			return false, "command uses substitution, subshell or file redirection; not covered by allow list"
		}
		return false, "not covered by allow list"
	}
	return true, ""
}

func matchAny(patterns []policyPattern, s string) (string, bool) {
	for _, pp := range patterns {
		if pp.re.MatchString(s) {
			return pp.pattern, true
		}
	}
	return "", false
}

func quoteAll(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = fmt.Sprintf("%q", s)
	}
	return out
}

// Config 是 shell tool 的配置。
type Config struct {
	Shell      string           // 默认 "sh"
	ShellArgs  []string         // 默认 ["-c"]
	WorkDir    string           // 工作目录
	MaxOutput  int              // 最大输出字节数(默认 65536)
	Timeout    int              // 超时秒数(默认 30)
	Policy     *Policy          // 命令策略(nil = 全部允许)
	Permission agent.Permission // 工具权限(默认 PermitAsk — 需审批)
	Sandbox    Sandbox          // nil 时沿用主机执行。后台任务也使用同一配置。
	allowSet   bool             // 内部: 显式 PermitAllow(零值与未设置歧义)
}

// WithPermitAllow 返回显式 PermitAllow 的配置副本。
func WithPermitAllow(cfg Config) Config {
	cfg.Permission = agent.PermitAllow
	cfg.allowSet = true
	return cfg
}

func (c Config) effectivePermission() agent.Permission {
	if c.allowSet && c.Permission == agent.PermitAllow {
		return agent.PermitAllow
	}
	switch c.Permission {
	case agent.PermitDeny:
		return agent.PermitDeny
	case agent.PermitAsk:
		return agent.PermitAsk
	}
	return agent.PermitAsk
}

// Result 是命令执行结果。
type Result struct {
	ExitCode  int    `json:"exit_code"`
	Output    string `json:"output"`
	Truncated bool   `json:"truncated,omitempty"`
}

type shellInput struct {
	Command string `json:"command"`
}

// executor 执行 shell 命令;测试时可注入 mock。
type executor func(ctx context.Context, shell string, args []string, workDir string) ([]byte, int, error)

// New 创建 shell 工具。
func New(cfg Config) agent.Tool {
	cfg.ShellArgs = slices.Clone(cfg.ShellArgs)
	return newShellTool(cfg, cfg.execute)
}

func (c Config) shellCommand() (string, []string) {
	shell := c.Shell
	if shell == "" {
		shell = defaultShell
	}
	shellArgs := c.ShellArgs
	if len(shellArgs) == 0 {
		shellArgs = []string{"-c"}
	}
	return shell, shellArgs
}

// checkCommand 去掉首尾空白后按 Policy 预检;无 Policy 时只拒绝空命令。
func (c Config) checkCommand(command string) (string, error) {
	command = strings.TrimSpace(command)
	if c.Policy != nil {
		if ok, reason := c.Policy.evaluate(command, c.literalShell()); !ok {
			return "", fmt.Errorf("shelltool: command denied: %s", reason)
		}
	} else if command == "" {
		return "", fmt.Errorf("shelltool: command denied: empty command")
	}
	return command, nil
}

func newShellTool(cfg Config, exec executor) agent.Tool {
	shell, shellArgs := cfg.shellCommand()
	serialGroup := toolName
	if cfg.Sandbox == nil || filepath.IsAbs(cfg.WorkDir) {
		if group := workspace.SerialGroup(cfg.WorkDir); group != "" {
			serialGroup = group
		}
	}
	maxOutput := cfg.MaxOutput
	if maxOutput <= 0 {
		maxOutput = defaultMaxOutput
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}

	call := func(ctx context.Context, args json.RawMessage) (string, error) {
		var in shellInput
		if len(args) > 0 && string(args) != "null" {
			if err := json.Unmarshal(args, &in); err != nil {
				return "", fmt.Errorf("shelltool: unmarshal args: %w", err)
			}
		}

		command, err := cfg.checkCommand(in.Command)
		if err != nil {
			return "", err
		}

		runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
		defer cancel()

		execArgs := append(append([]string{}, shellArgs...), command)
		output, exitCode, err := exec(runCtx, shell, execArgs, cfg.WorkDir)
		if err != nil {
			return "", fmt.Errorf("shelltool: execute: %w", err)
		}

		truncated, out := truncateHeadTail(output, maxOutput)
		result := Result{
			ExitCode:  exitCode,
			Output:    out,
			Truncated: truncated,
		}
		b, err := json.Marshal(result)
		if err != nil {
			return "", fmt.Errorf("shelltool: marshal result: %w", err)
		}
		return string(b), nil
	}

	return agent.Tool{
		Def: llm.ToolDef{
			Name:        toolName,
			Description: toolDescription,
			Parameters:  toolParameters,
		},
		Call:                call,
		Permission:          cfg.effectivePermission(),
		SerialGroup:         serialGroup,
		CallPermission:      cfg.callPermission,
		MatchApprovalPrefix: cfg.matchApprovalPrefix,
	}
}

func (c Config) execute(ctx context.Context, shell string, args []string, workDir string) ([]byte, int, error) {
	var output bytes.Buffer
	wait, err := c.start(ctx, shell, args, workDir, &output)
	if err != nil {
		return nil, -1, err
	}
	exitCode, err := wait()
	return output.Bytes(), exitCode, err
}

// truncateHeadTail 保留前一半与后一半字节,中间插入截断标记;总长度不超过 maxBytes。
func truncateHeadTail(data []byte, maxBytes int) (truncated bool, out string) {
	if maxBytes <= 0 || len(data) <= maxBytes {
		return false, string(data)
	}
	marker := fmt.Sprintf("\n[... truncated %d bytes ...]\n", len(data)-maxBytes)
	budget := maxBytes - len(marker)
	if budget <= 0 {
		budget = maxBytes // 标记比预算还长时的兜底
	}
	headSize := budget / 2
	tailSize := budget - headSize
	head := data[:headSize]
	tail := data[len(data)-tailSize:]
	return true, string(head) + marker + string(tail)
}
