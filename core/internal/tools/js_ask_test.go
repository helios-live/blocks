package tools

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestJSAskRoundTrip drives a real loc engine: a script's ask() must reach
// the asker as a question and get the picked answer back. Skipped when loc
// is not installed.
func TestJSAskRoundTrip(t *testing.T) {
	if _, err := exec.LookPath(LocBin()); err != nil {
		if _, err := os.Stat(LocBin()); err != nil {
			t.Skip("loc not installed")
		}
	}
	root := t.TempDir()
	t.Cleanup(func() {
		enginesMu.Lock()
		e := engines[root]
		enginesMu.Unlock()
		if e != nil {
			dropEngine(root, e)
		}
	})
	var seen []Question
	reply := []Answer{{Choices: []string{"Green"}}}
	ctx := WithAsker(context.Background(), func(_ context.Context, qs []Question) ([]Answer, error) {
		seen = qs
		return reply, nil
	})
	run := func(code string) Result {
		args, _ := json.Marshal(map[string]string{"code": code})
		return JSTool{}.Run(ctx, root, args)
	}

	res := run(`ask("Pick a colour?", ["Red", {label: "Green", description: "the nice one"}, "Blue"])`)
	if res.Error || res.Output != "RESULT: Green" {
		t.Fatalf("single: %q", res.Output)
	}
	if len(seen) != 1 || seen[0].Question != "Pick a colour?" || len(seen[0].Options) != 3 || seen[0].MultiSelect {
		t.Fatalf("asker saw %+v", seen)
	}
	if seen[0].Options[1].Description != "the nice one" {
		t.Fatalf("description lost: %+v", seen[0].Options)
	}

	reply = []Answer{{Choices: []string{"a", "c"}, Text: "d"}}
	res = run(`JSON.stringify(ask("Which?", ["a", "b", "c"], {multi: true}))`)
	if res.Error || !strings.Contains(res.Output, `["a","c","d"]`) {
		t.Fatalf("multi: %q", res.Output)
	}
	if !seen[0].MultiSelect {
		t.Fatalf("multi flag lost: %+v", seen[0])
	}

	reply = []Answer{{Text: "free answer"}}
	if res = run(`ask("Anything?")`); res.Error || !strings.Contains(res.Output, "free answer") {
		t.Fatalf("free text: %q", res.Output)
	}

	reply = []Answer{{Dismissed: true}}
	if res = run(`ask("Skip me?", ["x", "y"]) === ""`); res.Error || !strings.Contains(res.Output, "true") {
		t.Fatalf("dismissed: %q", res.Output)
	}
}
