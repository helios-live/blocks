package tools

import "testing"

func TestSplitFinished(t *testing.T) {
	cases := []struct {
		name, out, want string
		ok              bool
	}{
		{"plain", finishedOutput("done", "LOG: x"), "done", true},
		{"paragraphs", finishedOutput("one\n\ntwo", "fb"), "one\n\ntwo", true},
		{"status block", finishedOutput("Summary.\n\n```status\n{\"a\":1}\n```", "RESULT: 1\n\nmore"), "Summary.\n\n```status\n{\"a\":1}\n```", true},
		{"empty answer", finishedOutput("", "fb"), "", true},
		{"not finished", "LOG: hi", "", false},
		{"bad length", FinishedPrefix + "x\nbody", "body", true},
	}
	for _, c := range cases {
		got, ok := SplitFinished(c.out)
		if got != c.want || ok != c.ok {
			t.Errorf("%s: got %q,%v want %q,%v", c.name, got, ok, c.want, c.ok)
		}
	}
}
