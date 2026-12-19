package server

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/helios-live/blocks/core/internal/agent"
	"github.com/helios-live/blocks/core/internal/session"
)

// TestClaudeCodeEndToEnd runs a real turn on the Claude subscription: Claude
// Code must reach blocks' read tool over MCP and report the file's contents.
// It needs the CLI and a token, so it only runs when BLOCKS_CLAUDE_TOKEN_FILE
// points at a `claude setup-token` token.
func TestClaudeCodeEndToEnd(t *testing.T) {
	tokFile := os.Getenv("BLOCKS_CLAUDE_TOKEN_FILE")
	if tokFile == "" {
		t.Skip("BLOCKS_CLAUDE_TOKEN_FILE not set")
	}
	tok, err := os.ReadFile(tokFile)
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "secret.txt"), []byte("pineapple-42\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := New(Config{Provider: providerClaude, ClaudeToken: strings.TrimSpace(string(tok)), Root: root})
	s.cfg.ClaudeChatModel = "haiku"
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go s.Serve(ln)
	// Serve records the address on its goroutine; wait for it.
	for i := 0; i < 100 && s.baseURL() == "http://"; i++ {
		time.Sleep(10 * time.Millisecond)
	}

	st := s.register(session.New(root))
	var mu sync.Mutex
	var evs []agent.Event
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	err = st.agent.Run(ctx, st.sess, "Use the read tool on secret.txt and reply with its exact contents only.", func(e agent.Event) {
		mu.Lock()
		evs = append(evs, e)
		mu.Unlock()
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}

	var sawRead bool
	var text strings.Builder
	for _, e := range evs {
		if e.Type == "tool_result" && e.Tool == "read" && e.OK {
			sawRead = true
		}
		if e.Type == "token" {
			text.WriteString(e.Text)
		}
	}
	if !sawRead {
		t.Fatalf("read tool never ran through blocks; events: %+v", evs)
	}
	if !strings.Contains(text.String(), "pineapple-42") {
		t.Fatalf("answer missing file contents: %q", text.String())
	}
	if id, _ := st.sess.Claude(); id == "" {
		t.Fatal("no Claude Code session id recorded")
	}
	var roles []string
	for _, m := range st.sess.Snapshot() {
		roles = append(roles, string(m.Role))
	}
	t.Logf("transcript roles: %v", roles)
}
