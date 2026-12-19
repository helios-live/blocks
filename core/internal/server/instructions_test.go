package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/helios-live/blocks/core/internal/agent"
	"github.com/helios-live/blocks/core/internal/session"
)

// fakeHomeForInstructions points the agent's instruction lookup at a temp HOME
// so these tests never read the developer's real ~/.claude/CLAUDE.md.
func fakeHomeForInstructions(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	old := agent.HomeDirOverride
	agent.HomeDirOverride = home
	t.Cleanup(func() { agent.HomeDirOverride = old })
	return home
}

// writeGlobalInstructions creates one instruction candidate under the fake home
// and returns its full path.
func writeGlobalInstructions(t *testing.T, home, rel, body string) string {
	t.Helper()
	p := filepath.Join(home, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// configGET returns the decoded GET /config response, which is how the Settings
// UI learns the values it must not clobber.
func configGET(t *testing.T, s *Server) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/config", nil)
	req.Header.Set("Authorization", "Bearer "+s.token)
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET config: %d %s", rec.Code, rec.Body)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode config: %v (%s)", err, rec.Body)
	}
	return out
}

// A session registered at startup must carry the user's global instruction file,
// and the subagent runner it delegates through must inherit the same one.
func TestRegisterLoadsInstructions(t *testing.T) {
	configDirOverride = t.TempDir()
	defer func() { configDirOverride = testConfigDir }()
	home := fakeHomeForInstructions(t)
	want := writeGlobalInstructions(t, home, ".config/blocks/AGENTS.md", "always write tests")

	s := New(Config{Root: t.TempDir()})
	st := s.register(session.New(s.cfg.Root))

	if st.agent.Instructions == nil {
		t.Fatal("session agent has no instructions")
	}
	if st.agent.Instructions.Path != want || st.agent.Instructions.Text != "always write tests" {
		t.Fatalf("agent instructions = %+v, want %q", st.agent.Instructions, want)
	}
	if st.runner.instr == nil || st.runner.instr.Path != want {
		t.Fatalf("runner instructions = %+v, want path %q", st.runner.instr, want)
	}
}

// The instruction file is per installation, not per session, so a second
// session gets the same one without any extra wiring.
func TestInstructionsAreGlobal(t *testing.T) {
	configDirOverride = t.TempDir()
	defer func() { configDirOverride = testConfigDir }()
	home := fakeHomeForInstructions(t)
	writeGlobalInstructions(t, home, ".claude/CLAUDE.md", "be terse")

	s := New(Config{Root: t.TempDir()})
	a := s.register(session.New(s.cfg.Root))
	b := s.register(session.New(s.cfg.Root))

	if a.agent.Instructions == nil || b.agent.Instructions == nil {
		t.Fatal("one of the sessions missed the instructions")
	}
	if a.agent.Instructions.Path != b.agent.Instructions.Path {
		t.Fatalf("sessions disagree: %q vs %q", a.agent.Instructions.Path, b.agent.Instructions.Path)
	}
}

// GET /config reports which file is in force so Settings can show it, and omits
// the key when the user has none.
func TestConfigReportsInstructionPath(t *testing.T) {
	configDirOverride = t.TempDir()
	defer func() { configDirOverride = testConfigDir }()
	home := fakeHomeForInstructions(t)

	s := New(Config{Root: t.TempDir()})
	if got, ok := configGET(t, s)["instructions_path"]; ok && got != "" {
		t.Fatalf("instructions_path = %v, want absent", got)
	}

	want := writeGlobalInstructions(t, home, ".claude/CLAUDE.md", "be terse")
	if got, _ := configGET(t, s)["instructions_path"].(string); got != want {
		t.Fatalf("instructions_path = %q, want %q", got, want)
	}
}

// applyConfig re-reads the file, so editing it takes effect without a restart.
func TestApplyConfigReloadsInstructions(t *testing.T) {
	configDirOverride = t.TempDir()
	defer func() { configDirOverride = testConfigDir }()
	home := fakeHomeForInstructions(t)

	s := New(Config{Root: t.TempDir()})
	st := s.register(session.New(s.cfg.Root))
	if st.agent.Instructions != nil {
		t.Fatalf("expected no instructions initially, got %+v", st.agent.Instructions)
	}

	writeGlobalInstructions(t, home, ".claude/CLAUDE.md", "be terse")
	s.applyConfig()

	if st.agent.Instructions == nil || st.agent.Instructions.Text != "be terse" {
		t.Fatalf("instructions not reloaded: %+v", st.agent.Instructions)
	}
	if st.runner.instr == nil || st.runner.instr.Text != "be terse" {
		t.Fatalf("runner instructions not reloaded: %+v", st.runner.instr)
	}
}
