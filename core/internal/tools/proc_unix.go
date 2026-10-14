//go:build !windows

package tools

import (
	"os/exec"
	"syscall"
)

// setupProcess puts the command in its own process group so the whole tree can
// be signalled together on cancel.
func setupProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// terminate signals the command's entire process group, falling back to the
// direct process if the group has already gone away.
func terminate(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	pid := cmd.Process.Pid
	// Negative pid targets the process group created by Setpgid.
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
		return cmd.Process.Kill()
	}
	return nil
}
