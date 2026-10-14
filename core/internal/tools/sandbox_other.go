//go:build !darwin && !linux

package tools

// platformShellSandbox reports that this platform has no shell confinement, so
// the command runs unconfined. The app-level path sandbox still applies to the
// file tools; only shell commands lose the OS-level jail here.
func platformShellSandbox(root string) ([]string, bool) { return nil, false }
