//go:build !windows

package tools

import (
	"syscall"
	"time"
)

// StopLocJob stops a js background job and its children from the UI: TERM
// to its process group, KILL after 2s. loc sees it end and reports it.
func StopLocJob(pid int) {
	if pid <= 0 {
		return
	}
	syscall.Kill(-pid, syscall.SIGTERM)
	go func() {
		time.Sleep(2 * time.Second)
		syscall.Kill(-pid, syscall.SIGKILL)
	}()
}
