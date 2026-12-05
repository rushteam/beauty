//go:build !unix

package procwatch

import "os/exec"

// setProcessGroup 在非 Unix 平台保持 exec.CommandContext 的默认行为:只终止命令本身,
// 其派生的子进程可能残留。
func setProcessGroup(*exec.Cmd) {}
