package agent

import (
	"strings"
	"testing"
)

func TestSystemUpdate(t *testing.T) {
	sys := "new prompt"
	cases := []struct {
		name, resume, seen string
		want               bool
	}{
		{"fresh conversation gets --system-prompt", "", "", false},
		{"resumed, already seen", "s1", systemPrint(sys), false},
		{"resumed, prompt changed", "s1", systemPrint("old prompt"), true},
		{"resumed, recorded before prints", "s1", "", true},
	}
	for _, c := range cases {
		got := systemUpdate(c.resume, c.seen, sys)
		if (got != "") != c.want {
			t.Errorf("%s: got %q", c.name, got)
		}
		if got != "" && !strings.Contains(got, sys) {
			t.Errorf("%s: update lacks the prompt: %q", c.name, got)
		}
	}
}
