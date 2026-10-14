//go:build linux

package tools

import (
	"os"
	"os/exec"
	"path/filepath"
)

// platformShellSandbox confines a shell command with bubblewrap (bwrap) when it
// is available. The whole filesystem is bind-mounted read-only and the project
// root is re-mounted read-write on top, so a command can read the toolchain but
// can only mutate its own project.
//
// When bwrap is not installed (the common case on a stock machine) it falls
// back to running unconfined, exactly as before, rather than failing the call.
func platformShellSandbox(root string) ([]string, bool) {
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		return nil, false
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, false
	}
	args := []string{
		bwrap,
		"--ro-bind", "/", "/",
		"--bind", abs, abs,
		"--dev", "/dev",
		"--proc", "/proc",
		"--chdir", abs,
		"--unshare-pid",
		"--die-with-parent",
	}
	// A writable /tmp is expected by most build tooling; give it a private one
	// rather than exposing the host's.
	args = append(args, "--tmpfs", "/tmp")
	if t := os.TempDir(); t != "" && t != "/tmp" {
		args = append(args, "--bind", t, t)
	}
	return args, true
}
