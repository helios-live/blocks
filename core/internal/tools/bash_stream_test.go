package tools

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

// TestBashStreamsOutput checks that a command's output reaches the live sink
// while it runs, and that the streamed chunks add up to the final output.
func TestBashStreamsOutput(t *testing.T) {
	var mu sync.Mutex
	var got strings.Builder
	chunks := 0
	ctx := WithOutput(context.Background(), func(s string) {
		mu.Lock()
		defer mu.Unlock()
		chunks++
		got.WriteString(s)
	})
	args, _ := json.Marshal(map[string]any{"command": "echo one; sleep 0.2; echo two >&2; echo three"})
	res := BashTool{}.Run(WithAccess(ctx, AccessExec), t.TempDir(), args)
	if res.Error {
		t.Fatalf("unexpected error: %s", res.Output)
	}
	mu.Lock()
	defer mu.Unlock()
	if got.String() != res.Output {
		t.Fatalf("streamed %q, final %q", got.String(), res.Output)
	}
	if chunks < 2 {
		t.Fatalf("expected output in several chunks, got %d", chunks)
	}
}

// TestTeeWriterKeepsRunesWhole feeds a multi-byte character split across two
// writes; the sink must never see half of it.
func TestTeeWriterKeepsRunesWhole(t *testing.T) {
	var parts []string
	w := &teeWriter{sink: func(s string) { parts = append(parts, s) }}
	b := []byte("a€b") // € is 3 bytes
	w.Write(b[:2])
	w.Write(b[2:])
	for _, p := range parts {
		if !utf8.ValidString(p) {
			t.Fatalf("sink got invalid UTF-8 chunk %q", p)
		}
	}
	if strings.Join(parts, "") != "a€b" || w.String() != "a€b" {
		t.Fatalf("got parts %q, buffer %q", parts, w.String())
	}
}
