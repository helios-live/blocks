package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// unjailed carries the exec grant so these tests exercise job handling, not
// the OS sandbox (which cannot nest when the tests themselves run sandboxed).
func unjailed() context.Context { return WithAccess(context.Background(), AccessExec) }

func bashArgs(t *testing.T, v map[string]any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// An interjection moves a running command to the background: the call returns
// early with the output so far, and the job tool sees it finish.
func TestBashInterjectMovesToBackground(t *testing.T) {
	root := t.TempDir()
	jobs := NewJobs()
	defer jobs.KillAll()
	ch := make(chan struct{})
	ctx := WithInterject(WithJobs(unjailed(), jobs), ch)
	go func() { time.Sleep(300 * time.Millisecond); close(ch) }()

	start := time.Now()
	res := BashTool{}.Run(ctx, root, bashArgs(t, map[string]any{"command": "echo first; sleep 1.5; echo second"}))
	if time.Since(start) > time.Second {
		t.Fatalf("call did not return early (took %s)", time.Since(start))
	}
	if res.Error || !strings.Contains(res.Output, "moved to background as job bg1") || !strings.Contains(res.Output, "first") {
		t.Fatalf("unexpected result: %+v", res)
	}

	jt := NewJobTool(jobs)
	out := jt.Run(unjailed(), root, bashArgs(t, map[string]any{"action": "output", "id": "bg1", "wait_ms": 5000}))
	if !strings.Contains(out.Output, "second") || !strings.Contains(out.Output, "exit 0") {
		t.Fatalf("job output: %q", out.Output)
	}
	// Output already returned is not repeated (the status line, which echoes
	// the command, is skipped).
	if _, body, _ := strings.Cut(out.Output, "\n"); strings.Contains(body, "first") {
		t.Fatalf("job output repeated earlier text: %q", out.Output)
	}
}

// Without a jobs registry (subagents), an interjection is ignored.
func TestBashInterjectIgnoredWithoutJobs(t *testing.T) {
	ch := make(chan struct{})
	close(ch)
	ctx := WithInterject(unjailed(), ch)
	res := BashTool{}.Run(ctx, t.TempDir(), bashArgs(t, map[string]any{"command": "sleep 0.2; echo done"}))
	if res.Error || strings.TrimSpace(res.Output) != "done" {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestBashRunInBackgroundAndKill(t *testing.T) {
	root := t.TempDir()
	jobs := NewJobs()
	defer jobs.KillAll()
	ctx := WithJobs(unjailed(), jobs)
	res := BashTool{}.Run(ctx, root, bashArgs(t, map[string]any{"command": "sleep 30", "run_in_background": true}))
	if res.Error || !strings.Contains(res.Output, "bg1") {
		t.Fatalf("unexpected result: %+v", res)
	}
	jt := NewJobTool(jobs)
	if out := jt.Run(ctx, root, bashArgs(t, map[string]any{"action": "list"})); !strings.Contains(out.Output, "bg1 running") {
		t.Fatalf("list: %q", out.Output)
	}
	out := jt.Run(ctx, root, bashArgs(t, map[string]any{"action": "kill", "id": "bg1"}))
	if !strings.Contains(out.Output, "killed") {
		t.Fatalf("kill: %q", out.Output)
	}
}

// Stop still cancels a foreground command.
func TestBashCancelStillWorks(t *testing.T) {
	ctx, cancel := context.WithCancel(WithJobs(unjailed(), NewJobs()))
	go func() { time.Sleep(200 * time.Millisecond); cancel() }()
	res := BashTool{}.Run(ctx, t.TempDir(), bashArgs(t, map[string]any{"command": "sleep 10"}))
	if !res.Error || !strings.Contains(res.Output, "[cancelled]") {
		t.Fatalf("unexpected result: %+v", res)
	}
}
