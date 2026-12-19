package agent

import (
	"os"
	"path/filepath"
	"strings"
)

// HomeDirOverride, when set, replaces the user's home directory for instruction
// lookup. Tests point it at a temp dir so they never load the developer's own
// ~/.claude/CLAUDE.md.
var HomeDirOverride string

// LocIgnoreInstructions keeps the global instruction file out of the loc
// provider's prompt (blocksd --loc-no-instructions). Off by default: loc reads
// it like every other backend.
var LocIgnoreInstructions bool

// instructionPaths lists the global instruction files, most specific first.
// The first one that exists with content wins; the rest are ignored.
var instructionPaths = []string{
	filepath.Join(".config", "blocks", "AGENTS.md"),
	filepath.Join(".claude", "CLAUDE.md"),
}

// maxInstructionBytes caps how much of an instruction file reaches the system
// prompt. Without it a symlinked log or a runaway file would eat the context
// window on every round of every turn.
const maxInstructionBytes = 64 << 10

// InstructionFile is the user's global instruction file, loaded once when a
// session's agent is built.
type InstructionFile struct {
	// Path is where it was loaded from, so the prompt can say where the rules
	// came from and the UI can show it.
	Path string
	Text string
}

// LoadInstructions returns the first of instructionPaths that exists with
// non-empty content, or nil when the user has none. Candidates that are
// missing, empty or unreadable are skipped rather than reported: these files
// are advisory, and a broken one must never stop the daemon from starting.
func LoadInstructions() *InstructionFile {
	home := HomeDirOverride
	if home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return nil
		}
		home = h
	}
	if home == "" {
		return nil
	}
	for _, rel := range instructionPaths {
		p := filepath.Join(home, rel)
		b, err := os.ReadFile(p)
		if err != nil {
			// Missing (the common case) or unreadable: try the next candidate.
			continue
		}
		text := strings.TrimSpace(string(b))
		if text == "" {
			continue
		}
		if len(text) > maxInstructionBytes {
			text = strings.ToValidUTF8(text[:maxInstructionBytes], "") + "\n\n(truncated)"
		}
		return &InstructionFile{Path: p, Text: text}
	}
	return nil
}

// locSystem is the loc provider's system prompt: loc's own prompt, the
// status-block guide and, unless LocIgnoreInstructions, the global file.
func (a *Agent) locSystem(locPrompt string) string {
	s := locPrompt + "\n\n" + statusGuide
	if !LocIgnoreInstructions {
		if b := a.Instructions.Block(); b != "" {
			s += "\n\n" + b
		}
	}
	return s
}

// Block renders the file for the system prompt, empty when there is nothing to
// add. It is safe on a nil receiver so callers need no nil check.
func (f *InstructionFile) Block() string {
	if f == nil || f.Text == "" {
		return ""
	}
	return "Additional instructions from " + f.Path + ":\n\n" + f.Text
}
