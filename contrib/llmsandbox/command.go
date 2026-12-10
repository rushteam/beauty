package llmsandbox

import (
	"context"
	"os/exec"
)

func (s *Sandbox) linuxCommand(ctx context.Context, shell string, args []string, dir string) *exec.Cmd {
	launch := []string{
		"--unshare-all", "--unshare-user", "--disable-userns", "--new-session", "--die-with-parent", "--cap-drop", "ALL",
		"--dev", "/dev", "--proc", "/proc", "--tmpfs", "/tmp",
	}
	for _, system := range []string{"/usr", "/bin", "/sbin", "/lib", "/lib64", "/etc/ld.so.cache", "/etc/localtime"} {
		launch = append(launch, "--ro-bind-try", system, system)
	}
	bind := "--ro-bind"
	if s.mode == WorkspaceWrite {
		bind = "--bind"
	}
	launch = append(launch, bind, s.workspace, s.workspace, "--chdir", dir, "--", shell)
	return exec.CommandContext(ctx, s.launcher, append(launch, args...)...)
}

const darwinProfile = `(version 1)
(deny default)
(allow process-exec process-fork)
(allow sysctl-read)
(allow file-read*
  (subpath (param "WORKSPACE"))
  (subpath "/System/Library")
  (subpath "/usr/lib")
  (subpath "/usr/share")
  (subpath "/usr/bin")
  (subpath "/usr/sbin")
  (subpath "/bin")
  (subpath "/sbin")
  (literal "/")
  (literal "/private")
  (literal "/private/var/select/sh")
  (literal "/private/etc/localtime")
  (literal "/dev/null")
  (literal "/dev/urandom")
  (literal "/dev/random"))
(allow file-write* (literal "/dev/null"))
`

func (s *Sandbox) darwinCommand(ctx context.Context, shell string, args []string, dir string) *exec.Cmd {
	profile := darwinProfile
	if s.mode == WorkspaceWrite {
		profile += `(allow file-write* (subpath (param "WORKSPACE")))`
	}
	launch := []string{"-D", "WORKSPACE=" + s.workspace, "-p", profile, shell}
	cmd := exec.CommandContext(ctx, s.launcher, append(launch, args...)...)
	cmd.Dir = dir
	return cmd
}
