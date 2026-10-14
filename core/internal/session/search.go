package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

// Hit is one session matching a full-text search, with a snippet around the
// first match in the transcript (empty when only the title matched).
type Hit struct {
	Meta
	Snippet string `json:"snippet,omitempty"`
	InTitle bool   `json:"in_title,omitempty"`
}

// maxHits caps search results so a broad query stays cheap to render.
const maxHits = 50

// Search finds sessions whose title or user/assistant messages contain q
// (case-insensitive substring). Live sessions are searched in memory first so
// unsaved turns are found; stored sessions fill in the rest. Results are
// title matches first, then newest activity.
func Search(dir, q string, live []*Session) []Hit {
	q = strings.ToLower(strings.TrimSpace(q))
	out := []Hit{}
	if q == "" {
		return out
	}
	seen := map[string]bool{}
	for _, s := range live {
		if s == nil {
			continue
		}
		s.mu.Lock()
		m := metaOf(s)
		title := s.Title
		msgs := s.Messages
		s.mu.Unlock()
		seen[m.ID] = true
		if h, ok := match(q, m, title, msgs); ok {
			out = append(out, h)
		}
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".json") || seen[strings.TrimSuffix(name, ".json")] {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		// Cheap pre-filter before decoding: the raw JSON must contain the
		// query somewhere (escapes aside, which only cost a missed rare hit).
		if !strings.Contains(strings.ToLower(string(data)), q) {
			continue
		}
		var s Session
		if err := json.Unmarshal(data, &s); err != nil || s.ID == "" {
			continue
		}
		if h, ok := match(q, metaOf(&s), s.Title, s.Messages); ok {
			out = append(out, h)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].InTitle != out[j].InTitle {
			return out[i].InTitle
		}
		return out[i].LastActive.After(out[j].LastActive)
	})
	if len(out) > maxHits {
		out = out[:maxHits]
	}
	return out
}

func metaOf(s *Session) Meta {
	last := s.LastActive
	if last.IsZero() {
		last = s.CreatedAt
	}
	return Meta{
		ID: s.ID, Root: s.Root, Title: s.Title, ProjectID: s.ProjectID,
		CreatedAt: s.CreatedAt, LastActive: last, Archived: s.Archived,
		Messages: len(s.Messages),
	}
}

func match(q string, m Meta, title string, msgs []Message) (Hit, bool) {
	h := Hit{Meta: m}
	if strings.Contains(strings.ToLower(title), q) {
		h.InTitle = true
	}
	for _, msg := range msgs {
		if msg.Role != RoleUser && msg.Role != RoleAssistant {
			continue
		}
		if sn := snippet(msg.Content, q); sn != "" {
			h.Snippet = sn
			return h, true
		}
	}
	return h, h.InTitle
}

// snippet returns ~80 chars of text around the first match of q, or "".
func snippet(text, q string) string {
	lower := strings.ToLower(text)
	i := strings.Index(lower, q)
	if i < 0 || len(lower) != len(text) {
		// Lowercasing changed byte offsets (rare non-ASCII case); fall back
		// to matching without offsets.
		if i < 0 {
			return ""
		}
		return oneLine(truncRunes(text, 80))
	}
	start, end := i-30, i+len(q)+50
	if start < 0 {
		start = 0
	}
	if end > len(text) {
		end = len(text)
	}
	for start > 0 && !utf8.RuneStart(text[start]) {
		start--
	}
	for end < len(text) && !utf8.RuneStart(text[end]) {
		end++
	}
	s := oneLine(text[start:end])
	if start > 0 {
		s = "…" + s
	}
	if end < len(text) {
		s += "…"
	}
	return s
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
