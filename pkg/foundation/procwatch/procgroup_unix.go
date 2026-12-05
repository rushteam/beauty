//go:build unix

package procwatch

import (
	"os/exec"
	"syscall"
)

// setProcessGroup 让命令成为新进程组的组长,终止时连同子孙进程一起 SIGKILL。
func setProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
