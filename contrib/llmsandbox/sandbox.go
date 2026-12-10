// Package llmsandbox 为 shelltool 提供操作系统强制的工作区隔离。
package llmsandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Mode 控制工作区是否可写。两种模式均禁用网络。
type Mode string

const (
	ReadOnly       Mode = "read-only"
	WorkspaceWrite Mode = "workspace-write"
)

// Config 指定隔离模式和唯一可访问的工作区。
type Config struct {
	Mode      Mode // 默认 ReadOnly
	Workspace string
}

// Sandbox 实现 shelltool.Sandbox。使用 New 初始化。
type Sandbox struct {
	mode      Mode
	workspace string
	launcher  string
}

// New 对配置做校验并解析本机隔离程序。平台或程序不可用时返回错误。
func New(cfg Config) (*Sandbox, error) {
	if cfg.Mode == "" {
		cfg.Mode = ReadOnly
	}
	if cfg.Mode != ReadOnly && cfg.Mode != WorkspaceWrite {
		return nil, fmt.Errorf("llmsandbox: invalid mode %q", cfg.Mode)
	}
	if cfg.Workspace == "" {
		return nil, errors.New("llmsandbox: a workspace is required")
	}
	root, err := realDirectory(cfg.Workspace)
	if err != nil {
		return nil, err
	}
	for _, reserved := range []string{"/bin", "/dev", "/etc", "/lib", "/lib64", "/proc", "/sbin", "/sys", "/usr", "/System"} {
		if within(root, reserved) || within(reserved, root) {
			return nil, fmt.Errorf("llmsandbox: workspace %q overlaps a system directory", root)
		}
	}
	if root == "/tmp" || root == "/private/tmp" {
		return nil, fmt.Errorf("llmsandbox: workspace %q overlaps a temporary directory", root)
	}
	var launcher string
	switch runtime.GOOS {
	case "darwin":
		launcher = "/usr/bin/sandbox-exec"
		if _, err := os.Stat(launcher); err != nil {
			return nil, fmt.Errorf("llmsandbox: sandbox-exec: %w", err)
		}
	case "linux":
		launcher, err = exec.LookPath("bwrap")
		if err != nil {
			return nil, fmt.Errorf("llmsandbox: bubblewrap: %w", err)
		}
		launcher, err = filepath.Abs(launcher)
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("llmsandbox: unsupported platform %s", runtime.GOOS)
	}
	return &Sandbox{mode: cfg.Mode, workspace: root, launcher: launcher}, nil
}

// Start 启动隔离命令。workDir 为空时使用工作区根目录，相对路径以工作区为基准。
// 调用方必须调用一次返回的等待函数，获取退出码或执行错误。
func (s *Sandbox) Start(ctx context.Context, shell string, args []string, workDir string, output io.Writer) (func() (int, error), error) {
	cmd, err := s.command(ctx, shell, args, workDir)
	if err != nil {
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = output, output
	cmd.WaitDelay = 2 * time.Second
	configureCancellation(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return func() (int, error) {
		err := cmd.Wait()
		if ctx.Err() != nil {
			return -1, ctx.Err()
		}
		if err == nil {
			return 0, nil
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() >= 0 {
			return exitErr.ExitCode(), nil
		}
		return -1, err
	}, nil
}

func (s *Sandbox) command(ctx context.Context, shell string, args []string, workDir string) (*exec.Cmd, error) {
	if s == nil || s.launcher == "" {
		return nil, errors.New("llmsandbox: uninitialized sandbox")
	}
	if !filepath.IsAbs(workDir) {
		workDir = filepath.Join(s.workspace, workDir)
	}
	dir, err := realDirectory(workDir)
	if err != nil {
		return nil, err
	}
	if !within(s.workspace, dir) {
		return nil, fmt.Errorf("llmsandbox: work directory %q is outside the workspace", dir)
	}
	if !filepath.IsAbs(shell) {
		if strings.ContainsRune(shell, filepath.Separator) {
			return nil, errors.New("llmsandbox: use an absolute shell path")
		}
		shell = filepath.Join("/bin", shell)
	}
	var cmd *exec.Cmd
	if runtime.GOOS == "linux" {
		cmd = s.linuxCommand(ctx, shell, args, dir)
	} else {
		cmd = s.darwinCommand(ctx, shell, args, dir)
	}
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "LANG=C", "HOME=/tmp", "TMPDIR=/tmp"}
	return cmd, nil
}

func realDirectory(name string) (string, error) {
	full, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	full, err = filepath.EvalSymlinks(full)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(full)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("llmsandbox: %q is not a directory", full)
	}
	return full, nil
}

func within(root, dir string) bool {
	rel, err := filepath.Rel(root, dir)
	return err == nil && filepath.IsLocal(rel)
}
