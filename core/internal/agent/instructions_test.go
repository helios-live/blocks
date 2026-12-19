package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/helios-live/blocks/core/internal/governor"
	"github.com/helios-live/blocks/core/internal/provider"
	"github.com/helios-live/blocks/core/internal/session"
	"github.com/helios-live/blocks/core/internal/tools"
)

// fakeHome points the instruction lookup at a temp dir for the test, so the
// developer's real ~/.claude/CLAUDE.md never leaks into assertions.
func fakeHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	old := HomeDirOverride
	HomeDirOverride = home
	t.Cleanup(func() { HomeDirOverride = old })
	return home
}

// writeInstruction creates one candidate file under the fake home.
func writeInstruction(t *testing.T, home, rel, body string) {
	t.Helper()
	p := filepath.Join(home, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoadInstructions(t *testing.T) {
	t.Run("AGENTS.md wins", func(t *testing.T) {
		home := fakeHome(t)
		writeInstruction(t, home, ".config/blocks/AGENTS.md", "use tabs")
		writeInstruction(t, home, ".claude/CLAUDE.md", "use spaces")

		inst := LoadInstructions()
		if inst == nil {
			t.Fatal("no instructions loaded")
		}
		want := filepath.Join(home, ".config/blocks/AGENTS.md")
		if inst.Path != want || inst.Text != "use tabs" {
			t.Fatalf("got %+v, want path %q text %q", inst, want, "use tabs")
		}
		if block := inst.Block(); !strings.Contains(block, want) || !strings.Contains(block, "use tabs") {
			t.Fatalf("block missing path or text: %q", block)
		}
	})

	t.Run("falls back to CLAUDE.md", func(t *testing.T) {
		home := fakeHome(t)
		writeInstruction(t, home, ".claude/CLAUDE.md", "use spaces")

		inst := LoadInstructions()
		if inst == nil {
			t.Fatal("no instructions loaded")
		}
		if want := filepath.Join(home, ".claude/CLAUDE.md"); inst.Path != want || inst.Text != "use spaces" {
			t.Fatalf("got %+v, want %q", inst, want)
		}
	})

	t.Run("none present", func(t *testing.T) {
		fakeHome(t)
		inst := LoadInstructions()
		if inst != nil {
			t.Fatalf("expected nil, got %+v", inst)
		}
		// The block helper must be safe on a nil receiver.
		if block := inst.Block(); block != "" {
			t.Fatalf("nil block = %q, want empty", block)
		}
	})

	t.Run("empty file falls through", func(t *testing.T) {
		home := fakeHome(t)
		writeInstruction(t, home, ".config/blocks/AGENTS.md", "  \n\t\n")
		writeInstruction(t, home, ".claude/CLAUDE.md", "use spaces")

		inst := LoadInstructions()
		if inst == nil {
			t.Fatal("no instructions loaded")
		}
		if want := filepath.Join(home, ".claude/CLAUDE.md"); inst.Path != want {
			t.Fatalf("path = %q, want %q (empty file must be skipped)", inst.Path, want)
		}
	})

	t.Run("both empty", func(t *testing.T) {
		home := fakeHome(t)
		writeInstruction(t, home, ".config/blocks/AGENTS.md", "")
		writeInstruction(t, home, ".claude/CLAUDE.md", "\n")
		if inst := LoadInstructions(); inst != nil {
			t.Fatalf("expected nil, got %+v", inst)
		}
	})

	t.Run("oversized file is truncated", func(t *testing.T) {
		home := fakeHome(t)
		writeInstruction(t, home, ".config/blocks/AGENTS.md", strings.Repeat("a", maxInstructionBytes+100))

		inst := LoadInstructions()
		if inst == nil {
			t.Fatal("no instructions loaded")
		}
		if !strings.HasSuffix(inst.Text, "(truncated)") {
			t.Fatalf("expected truncation marker, got tail %q", inst.Text[len(inst.Text)-40:])
		}
		if n := len(inst.Text); n > maxInstructionBytes+len("\n\n(truncated)") {
			t.Fatalf("text length = %d, want <= %d", n, maxInstructionBytes+len("\n\n(truncated)"))
		}
	})
}

// captureSystem runs one turn against a stub provider and returns the system
// message the model actually received.
func chatFirstSystem(t *testing.T, instr *InstructionFile, systemOverride string) string {
	t.Helper()
	var captured string
	srv := newStubServer(t, &captured)

	agent := &Agent{
		Instructions: instr,
		// The stub model never calls a tool, so an empty registry is enough.
		Tools:  tools.NewRegistry(),
		System: systemOverride,
	}
	agent.Configure(provider.NewClient(srv.URL, "k"), "m", &governor.Governor{Root: t.TempDir()})

	sess := session.New(t.TempDir())
	if err := agent.Run(context.Background(), sess, "hi", func(Event) {}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if captured == "" {
		t.Fatal("no system message captured")
	}
	return captured
}

// newStubServer answers every chat request with a single assistant message and
// records the system message it was sent.
func newStubServer(t *testing.T, captured *string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		for _, m := range body.Messages {
			if m.Role == "system" {
				*captured = m.Content
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A model that never asks for a tool keeps the loop to one round, so the stub
// server needs no tool schemas to exercise the system prompt.
func TestInstructionsReachSystemPrompt(t *testing.T) {
	home := fakeHome(t)
	writeInstruction(t, home, ".config/blocks/AGENTS.md", "always write tests")

	got := chatFirstSystem(t, LoadInstructions(), "")

	if !strings.HasPrefix(got, defaultSystem) {
		t.Fatalf("built-in prompt must survive; system starts %q", got[:60])
	}
	if !strings.Contains(got, "always write tests") {
		t.Fatalf("instructions missing from system prompt: %q", got)
	}
	if !strings.Contains(got, filepath.Join(home, ".config/blocks/AGENTS.md")) {
		t.Fatalf("instruction file path missing from system prompt: %q", got)
	}
}

// With no instruction file the prompt is byte-for-byte the built-in one, so
// existing behaviour (and any prompt caching) is untouched.
func TestNoInstructionsLeavesSystemPromptAlone(t *testing.T) {
	fakeHome(t)
	if got := chatFirstSystem(t, LoadInstructions(), ""); got != defaultSystem {
		t.Fatalf("system prompt changed without instructions:\n%q", got)
	}
}

// An explicit Agent.System stays the base prompt, with the file appended.
func TestInstructionsAppendToCustomSystem(t *testing.T) {
	home := fakeHome(t)
	writeInstruction(t, home, ".claude/CLAUDE.md", "be terse")

	got := chatFirstSystem(t, LoadInstructions(), "custom base")
	if !strings.HasPrefix(got, "custom base") {
		t.Fatalf("custom system prompt lost: %q", got)
	}
	if !strings.Contains(got, "be terse") {
		t.Fatalf("instructions missing: %q", got)
	}
}
