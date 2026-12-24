package session

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSaidLog(t *testing.T) {
	s := New("/p")
	s.AddSaid("  one ")
	s.AddSaid("")
	s.AddOpened("Docs")
	s.AddSaid("one")
	s.Unsay("one") // the newest goes
	s.Append(Message{Role: RoleUser, Content: "[background job 1 exited with code 0 after 1.0s: x]"})
	got := s.SaidSnapshot()
	if len(got) != 2 || got[0].User != "one" || got[1].Opened != "Docs" {
		t.Fatalf("said = %+v", got)
	}

	dir := t.TempDir()
	if err := s.Save(dir); err != nil {
		t.Fatal(err)
	}
	if l, err := Load(dir, s.ID); err != nil || len(l.SaidSnapshot()) != 2 {
		t.Fatalf("not saved with the session: %v", err)
	}

	long := "open a session " + strings.Repeat("ă", maxSaidText) + " for the docs"
	for range maxSaid + 5 {
		s.AddSaid(long)
	}
	got = s.SaidSnapshot()
	last := got[len(got)-1].User
	if len(got) != maxSaid || len(last) > maxSaidText+20 || !utf8.ValidString(last) ||
		!strings.HasPrefix(last, "open a session") || !strings.HasSuffix(last, "for the docs") {
		t.Fatalf("not bounded: %d entries, %d bytes", len(got), len(last))
	}
	s.Unsay(long)
	if n := len(s.SaidSnapshot()); n != maxSaid-1 {
		t.Fatalf("a clipped message was not taken back: %d", n)
	}
}
