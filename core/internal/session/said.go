package session

import (
	"slices"
	"strings"
	"unicode/utf8"
)

// Bounds on the said log: entries kept, and bytes kept of each.
const (
	maxSaid     = 40
	maxSaidText = 4000
)

// Said is one entry of the log the governor reads to tell whether the user
// asked for a new session: a message the user typed, or a session opened from
// this chat since. The transcript can't serve for that: its user messages
// include background-job notes and first messages written by an agent.
type Said struct {
	User   string `json:"user,omitempty"`
	Opened string `json:"opened,omitempty"`
}

// AddSaid logs a message the user typed. Only the endpoint the user's own
// messages arrive on may call it.
func (s *Session) AddSaid(text string) { s.logSaid(Said{User: clipSaid(text)}) }

// AddOpened logs a session opened from this chat.
func (s *Session) AddOpened(what string) { s.logSaid(Said{Opened: clipSaid(what)}) }

func (s *Session) logSaid(e Said) {
	if e == (Said{}) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Said = append(s.Said, e)
	if n := len(s.Said) - maxSaid; n > 0 {
		s.Said = slices.Clone(s.Said[n:])
	}
}

// Unsay drops the newest entry for a message the user took back.
func (s *Session) Unsay(text string) {
	text = clipSaid(text)
	if text == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.Said) - 1; i >= 0; i-- {
		if s.Said[i].User == text {
			s.Said = slices.Delete(s.Said, i, i+1)
			return
		}
	}
}

// SaidSnapshot returns a copy of the log, oldest first.
func (s *Session) SaidSnapshot() []Said {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.Said)
}

// clipSaid shortens a long message from the middle: a request usually sits at
// its start or end, around whatever was pasted.
func clipSaid(t string) string {
	t = strings.TrimSpace(t)
	if len(t) <= maxSaidText {
		return t
	}
	a, b := maxSaidText/2, len(t)-maxSaidText/2
	for a > 0 && !utf8.RuneStart(t[a]) {
		a--
	}
	for b < len(t) && !utf8.RuneStart(t[b]) {
		b++
	}
	return t[:a] + "\n[...]\n" + t[b:]
}
