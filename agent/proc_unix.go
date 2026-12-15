//go:build unix

package agent

import (
	"os/exec"
	"syscall"
)

// killGroup starts the command in its own process group and makes cancellation kill the whole group.
func killGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // negative pid = the whole group
	}
}
