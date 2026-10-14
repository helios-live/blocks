//go:build windows

package tools

import "os/exec"

// setupProcess is a no-op on Windows; job objects would be needed to kill a
// whole tree, which the app does not currently target.
func setupProcess(cmd *exec.Cmd) {}

// terminate kills the direct process.
func terminate(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}
