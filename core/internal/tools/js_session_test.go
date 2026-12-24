package tools

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestJSSessionsDontBlock drives real loc engines: a long script in one
// session must not hold up another, a call waiting for its own session's
// script can be cancelled without losing the context, and the store is shared.
func TestJSSessionsDontBlock(t *testing.T) {
	if _, err := exec.LookPath(LocBin()); err != nil {
		t.Skip("loc not installed")
	}
	root := tmpRoot(t)
	if err := os.MkdirAll(root+"/.dream", 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { CloseJS("a"); CloseJS("b") })
	OpenJS("a")
	OpenJS("b")
	run := func(ctx context.Context, id, code string) Result {
		args, _ := json.Marshal(map[string]string{"code": code})
		return JSTool{}.Run(WithJSSession(ctx, id), root, args)
	}
	bg := context.Background()
	if r := run(bg, "a", "var kept = 7; store.set('a', 1)"); r.Error {
		t.Fatalf("a: %+v", r)
	}
	if r := run(bg, "b", "store.set('b', 2)"); r.Error {
		t.Fatalf("b: %+v", r)
	}

	long := make(chan Result, 1)
	go func() { long <- run(bg, "a", "sleep(4000); kept") }()
	time.Sleep(500 * time.Millisecond)

	start := time.Now()
	if r := run(bg, "b", "typeof kept"); r.Error || !strings.Contains(r.Output, "undefined") {
		t.Fatalf("b during a: %+v", r)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("b waited %s for a", d)
	}

	ctx, cancel := context.WithTimeout(bg, 200*time.Millisecond)
	defer cancel()
	start = time.Now()
	if r := run(ctx, "a", "1"); !r.Error || !strings.Contains(r.Output, "not run") {
		t.Fatalf("queued call: %+v", r)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("cancelling the wait took %s", d)
	}
	if r := <-long; r.Error || !strings.Contains(r.Output, "7") {
		t.Fatalf("long script: %+v", r)
	}
	if r := run(bg, "a", "store.set('c', 3); store.keys().join()"); r.Error || !strings.Contains(r.Output, "a,b,c") {
		t.Fatalf("shared store: %+v", r)
	}

	// Closing a session ends its context and its subagents', for good.
	OpenSubagentJS("a", "a-sub")
	if r := run(bg, "a-sub", "1"); r.Error {
		t.Fatalf("subagent: %+v", r)
	}
	CloseJS("a")
	OpenSubagentJS("a", "a-late")
	for _, id := range []string{"a", "a-sub", "a-late"} {
		if r := run(bg, id, "1"); !r.Error || !strings.Contains(r.Output, "closed") {
			t.Fatalf("%s after close: %+v", id, r)
		}
	}
	if r := run(bg, "b", "1"); r.Error {
		t.Fatalf("b after closing a: %+v", r)
	}
}
