//go:build !unix

package llmsandbox

import "os/exec"

func configureCancellation(*exec.Cmd) {}
