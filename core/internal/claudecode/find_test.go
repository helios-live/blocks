package claudecode

import (
	"os"
	"path/filepath"
	"testing"
)

// An app opened from Finder runs with a bare PATH; the CLI must still be found.
func TestFindClaudeBarePath(t *testing.T) {
	home, _ := os.UserHomeDir()
	if _, err := os.Stat(filepath.Join(home, ".local", "bin", "claude")); err != nil {
		t.Skip("no ~/.local/bin/claude on this machine")
	}
	t.Setenv("PATH", "/usr/bin:/bin:/usr/sbin:/sbin")
	if got := findClaude(); !filepath.IsAbs(got) {
		t.Fatalf("findClaude() = %q, want an absolute path", got)
	}
}
