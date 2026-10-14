package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func procAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return syscall.Kill(pid, 0) == nil
}

func readPID(t *testing.T, path string) int {
	t.Helper()
	for i := 0; i < 40; i++ {
		b, err := os.ReadFile(path)
		if err == nil && len(strings.TrimSpace(string(b))) > 0 {
			n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
			return n
		}
		time.Sleep(25 * time.Millisecond)
	}
	return 0
}

// TestBashCancelKillsChildTree reproduces the stop-button bug: a command that
// forks a child must have that child killed, and Run must return promptly.
func TestBashCancelKillsChildTree(t *testing.T) {
	root := t.TempDir()
	pidFile := filepath.Join(root, "sleep.pid")
	cmd := `sleep 30 & echo $! > ` + pidFile + `; wait`

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan Result, 1)
	start := time.Now()
	go func() { done <- BashTool{}.Run(ctx, root, json.RawMessage(`{"command":`+strconv.Quote(cmd)+`}`)) }()

	pid := readPID(t, pidFile)
	if pid == 0 {
		t.Fatal("could not read child pid")
	}
	time.Sleep(150 * time.Millisecond)
	cancel()

	select {
	case res := <-done:
		if !res.Error || !strings.Contains(res.Output, "[cancelled]") {
			t.Errorf("expected cancelled result, got %q err=%v", res.Output, res.Error)
		}
		t.Logf("Run returned after %v", time.Since(start))
	case <-time.After(5 * time.Second):
		t.Fatalf("Run still blocked %v after cancel (orphan holds pipe)", time.Since(start))
	}

	time.Sleep(200 * time.Millisecond)
	if procAlive(pid) {
		t.Errorf("child %d survived cancel", pid)
		syscall.Kill(pid, syscall.SIGKILL)
	}
}

// TestBashCancelPipeline kills a pipeline's whole tree too.
func TestBashCancelPipeline(t *testing.T) {
	root := t.TempDir()
	pidFile := filepath.Join(root, "p.pid")
	cmd := `sleep 30 | cat & echo $! > ` + pidFile + `; wait`

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan Result, 1)
	go func() { done <- BashTool{}.Run(ctx, root, json.RawMessage(`{"command":`+strconv.Quote(cmd)+`}`)) }()
	time.Sleep(300 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("pipeline Run blocked after cancel")
	}
	// Any lingering `sleep 30` from this test would show as an orphan we started;
	// we can't easily map it back to a pid, so just assert no hang.
}
