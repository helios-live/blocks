//go:build windows

package tools

import "os"

// StopLocJob stops a js background job (no process groups here).
func StopLocJob(pid int) {
	if p, err := os.FindProcess(pid); err == nil && pid > 0 {
		p.Kill()
	}
}
