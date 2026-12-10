package shelltool

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/rushteam/beauty/contrib/llm/agent"
)

// PrefixDecision 是命令前缀规则的决议。
type PrefixDecision string

const (
	PrefixAllow     PrefixDecision = "allow"
	PrefixPrompt    PrefixDecision = "prompt"
	PrefixForbidden PrefixDecision = "forbidden"
)

// PrefixRule 按参数匹配命令。Match 和 NotMatch 是创建策略时检查的示例。
type PrefixRule struct {
	Prefix   []string       `json:"prefix"`
	Decision PrefixDecision `json:"decision"`
	Match    []string       `json:"match,omitempty"`
	NotMatch []string       `json:"not_match,omitempty"`
}

func (r PrefixRule) validate() error {
	if len(r.Prefix) == 0 || r.Prefix[0] == "" {
		return fmt.Errorf("shelltool: command prefix requires an executable")
	}
	switch r.Decision {
	case PrefixAllow, PrefixPrompt, PrefixForbidden:
	default:
		return fmt.Errorf("shelltool: invalid command prefix decision %q", r.Decision)
	}
	for _, command := range r.Match {
		if !matchPrefix(command, r.Prefix) {
			return fmt.Errorf("shelltool: prefix %q does not match example %q", r.Prefix, command)
		}
	}
	for _, command := range r.NotMatch {
		if matchPrefix(command, r.Prefix) {
			return fmt.Errorf("shelltool: prefix %q matches negative example %q", r.Prefix, command)
		}
	}
	return nil
}

func (p *Policy) segmentDecision(segment string) PrefixDecision {
	if p == nil || len(p.prefixRules) == 0 {
		return ""
	}
	args, complete := scanLiteralArgs(segment)
	var decision PrefixDecision
	for _, rule := range p.prefixRules {
		if !hasArgPrefix(args, rule.Prefix) {
			continue
		}
		switch rule.Decision {
		case PrefixForbidden:
			return PrefixForbidden
		case PrefixPrompt:
			decision = PrefixPrompt
		case PrefixAllow:
			if complete && decision == "" {
				decision = PrefixAllow
			}
		}
	}
	return decision
}

func (p *Policy) prefixDecision(segments []string, opaque bool) PrefixDecision {
	allAllowed := !opaque && len(segments) > 0
	prompt := false
	for _, segment := range segments {
		switch p.segmentDecision(segment) {
		case PrefixForbidden:
			return PrefixForbidden
		case PrefixPrompt:
			prompt = true
			allAllowed = false
		case PrefixAllow:
		default:
			allAllowed = false
		}
	}
	if prompt {
		return PrefixPrompt
	}
	if allAllowed {
		return PrefixAllow
	}
	return ""
}

func (c Config) literalShell() bool {
	shell, args := c.shellCommand()
	return (shell == "sh" || shell == "/bin/sh") && slices.Equal(args, []string{"-c"})
}

func (c Config) callPermission(args json.RawMessage) agent.Permission {
	perm := c.effectivePermission()
	if perm == agent.PermitDeny || c.Policy == nil || len(c.Policy.prefixRules) == 0 {
		return perm
	}
	var in shellInput
	if json.Unmarshal(args, &in) != nil {
		return perm
	}
	if _, err := c.checkCommand(in.Command); err != nil {
		return agent.PermitDeny
	}
	segments, opaque := splitCommand(strings.TrimSpace(in.Command))
	switch c.Policy.prefixDecision(segments, opaque) {
	case PrefixPrompt:
		return agent.PermitAsk
	case PrefixAllow:
		if c.literalShell() && c.Permission != agent.PermitAsk {
			return agent.PermitAllow
		}
	}
	return perm
}

func (c Config) matchApprovalPrefix(args json.RawMessage, prefix []string) bool {
	var in shellInput
	return c.literalShell() && json.Unmarshal(args, &in) == nil && matchPrefix(in.Command, prefix)
}

func matchPrefix(command string, prefix []string) bool {
	args, complete := scanLiteralArgs(strings.Trim(command, " \t"))
	return complete && len(prefix) > 0 && prefix[0] != "" && hasArgPrefix(args, prefix)
}

func hasArgPrefix(args, prefix []string) bool {
	return len(args) >= len(prefix) && slices.Equal(args[:len(prefix)], prefix)
}

// scanLiteralArgs 返回遇到展开、控制符或重定向之前已确定的参数。
// 只有完整的字面命令可以命中自动放行规则。
func scanLiteralArgs(command string) (args []string, complete bool) {
	var word strings.Builder
	var quote rune
	started := false
	for _, ch := range command {
		if ch < ' ' && ch != '\t' || ch == 127 {
			return args, false
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			} else if quote == '"' && strings.ContainsRune("$`\\", ch) {
				return args, false
			} else {
				word.WriteRune(ch)
			}
			continue
		}
		switch ch {
		case ' ', '\t':
			if started {
				args = append(args, word.String())
				word.Reset()
				started = false
			}
		case '\'', '"':
			started = true
			quote = ch
		case '<', '>':
			if started {
				args = append(args, word.String())
			}
			return args, false
		default:
			if strings.ContainsRune("$`\\*?[]~#&|;()!{}", ch) {
				return args, false
			}
			started = true
			word.WriteRune(ch)
		}
	}
	if quote != 0 {
		return args, false
	}
	if started {
		args = append(args, word.String())
	}
	// 带赋值前缀的命令、关键字和空命令不视为可授权的可执行文件。
	if len(args) == 0 || args[0] == "" || strings.ContainsRune(args[0], '=') {
		return nil, false
	}
	switch args[0] {
	case "if", "then", "elif", "else", "fi", "for", "while", "until", "do", "done", "case", "esac", "in", "function", "select", "time":
		return nil, false
	}
	return args, true
}
