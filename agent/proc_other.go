//go:build !unix

package agent

import "os/exec"

// killGroup: process groups are Unix-only; elsewhere only the shell itself is killed on cancel.
func killGroup(cmd *exec.Cmd) {}
