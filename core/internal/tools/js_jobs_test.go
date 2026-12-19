package tools

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// TestJSJobWake needs a loc binary with background jobs: set BLOCKS_LOC_BIN.
func TestJSJobWake(t *testing.T) {
	if os.Getenv("BLOCKS_LOC_BIN") == "" {
		t.Skip("BLOCKS_LOC_BIN not set")
	}
	root := t.TempDir()
	woke := make(chan string, 4)
	ctx := WithJobHost(context.Background(), &JobHost{Wake: func(_ int, s string) { woke <- s }})
	res := JSTool{}.Run(ctx, root, []byte(`{"code":"exec('sleep 0.3; echo bye; exit 5', {background: true}).id"}`))
	if res.Error || !strings.Contains(res.Output, "RESULT: 1") {
		t.Fatalf("start: %+v", res)
	}
	select {
	case s := <-woke:
		if !strings.Contains(s, "background job 1 exited with code 5") || !strings.Contains(s, "bye") {
			t.Fatalf("wake: %q", s)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no wake-up")
	}
	// The context keeps working after an event went by.
	res = JSTool{}.Run(ctx, root, []byte(`{"code":"jobs.list()[0].code"}`))
	if res.Error || !strings.Contains(res.Output, "RESULT: 5") {
		t.Fatalf("after: %+v", res)
	}
	// A job the script waits on doesn't wake anyone.
	res = JSTool{}.Run(ctx, root, []byte(`{"code":"jobs.wait(exec('true', {background: true}).id).state"}`))
	if res.Error || !strings.Contains(res.Output, "exited") {
		t.Fatalf("wait: %+v", res)
	}
	select {
	case s := <-woke:
		t.Fatalf("unexpected wake %q", s)
	case <-time.After(500 * time.Millisecond):
	}
	enginesMu.Lock()
	e := engines[root]
	enginesMu.Unlock()
	dropEngine(root, e)
}
