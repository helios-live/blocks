package agent

import (
	"strings"
	"testing"
)

func TestLocSystemInstructions(t *testing.T) {
	a := &Agent{Instructions: &InstructionFile{Path: "/home/u/.claude/CLAUDE.md", Text: "be brief"}}
	t.Cleanup(func() { LocIgnoreInstructions = false })

	LocIgnoreInstructions = false
	if got := a.locSystem("LOC"); !strings.Contains(got, "be brief") || !strings.HasPrefix(got, "LOC") {
		t.Fatalf("default loc prompt misses the global file: %q", got)
	}
	LocIgnoreInstructions = true
	if got := a.locSystem("LOC"); strings.Contains(got, "be brief") {
		t.Fatalf("--loc-no-instructions still sends the global file: %q", got)
	}
	if got := (&Agent{}).locSystem("LOC"); got != "LOC\n\n"+statusGuide {
		t.Fatalf("no file: %q", got)
	}
}
