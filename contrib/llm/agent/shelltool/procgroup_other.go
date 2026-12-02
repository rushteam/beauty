//go:build !unix

package shelltool

import "os/exec"

func setProcessGroup(*exec.Cmd) {}

// killProcessGroup 在非 Unix 平台只能终止 shell 进程本身,其派生的子进程可能残留。
func killProcessGroup(cmd *exec.Cmd) error {
	return cmd.Process.Kill()
}
