//go:build unix

package deploy

import (
	"os/exec"
	"syscall"
)

// setProcessGroup runs cmd in its own process group so a timeout kills
// everything the build command spawned, not just the shell.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
