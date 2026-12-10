package shelltool

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"time"
)

const waitDelay = 2 * time.Second

// Sandbox 启动受隔离的命令，返回只调用一次的等待函数。
// 实现负责响应启动与执行期间的 ctx 取消，并串行写入合并后的 stdout/stderr。
// 等待函数在输出结束后返回。正常退出（含非零退出码）返回退出码和 nil，
// 取消或执行失败返回错误。启动失败应直接返回错误。
type Sandbox interface {
	Start(ctx context.Context, shell string, args []string, workDir string, output io.Writer) (wait func() (int, error), err error)
}

func (c Config) start(ctx context.Context, shell string, args []string, workDir string, output io.Writer) (func() (int, error), error) {
	if c.Sandbox != nil {
		wait, err := c.Sandbox.Start(ctx, shell, args, workDir, output)
		if err == nil && wait == nil {
			return nil, errors.New("shelltool: sandbox returned no wait function")
		}
		return wait, err
	}
	cmd := exec.CommandContext(ctx, shell, args...)
	cmd.Dir = workDir
	cmd.Stdout, cmd.Stderr = output, output
	cmd.WaitDelay = waitDelay
	setProcessGroup(cmd)
	cmd.Cancel = func() error { return killProcessGroup(cmd) }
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
