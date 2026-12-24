package session

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// minPruneChars is the smallest message worth pruning: below it the note left
// in its place saves next to nothing.
const minPruneChars = 800

// PruneCandidate is a message that may be pruned. ID is its index in the
// transcript, which never changes because the transcript is append-only.
type PruneCandidate struct {
	ID      int
	Role    Role
	Name    string // tool name, on a tool result
	Args    string // the call's arguments, on a tool result
	Content string
}

func (c PruneCandidate) size() int { return len(c.Content) + len(c.Args) }

// Tokens is the candidate's rough size.
func (c PruneCandidate) Tokens() int { return c.size() / 4 }

// callOf finds the tool call that message i answers. Ids are only matched
// within the round: some local servers reuse them from one round to the next.
func callOf(msgs []Message, i int) (msg, call int, ok bool) {
	j := i
	for j >= 0 && msgs[j].Role == RoleTool {
		j--
	}
	if j < 0 || msgs[j].Role != RoleAssistant {
		return 0, 0, false
	}
	for k, c := range msgs[j].ToolCalls {
		if c.ID == msgs[i].ToolCallID {
			return j, k, true
		}
	}
	return 0, 0, false
}

// pruneCandidates lists what may be pruned: tool results and long assistant
// messages older than the last keepTurns user messages. What the user wrote is
// never a candidate. Callers hold s.mu.
func (s *Session) pruneCandidates(keepTurns int) []PruneCandidate {
	cut := len(s.Messages)
	for n := 0; n < keepTurns; {
		cut--
		if cut < 0 {
			return nil
		}
		if s.Messages[cut].Role == RoleUser {
			n++
		}
	}
	var out []PruneCandidate
	for i, m := range s.Messages[:cut] {
		if m.Pruned != "" || (m.Role != RoleTool && m.Role != RoleAssistant) {
			continue
		}
		c := PruneCandidate{ID: i, Role: m.Role, Name: m.Name, Content: m.Content}
		if m.Role == RoleTool {
			if j, k, ok := callOf(s.Messages, i); ok {
				c.Args = s.Messages[j].ToolCalls[k].Function.Arguments
			}
		}
		if c.size() >= minPruneChars {
			out = append(out, c)
		}
	}
	return out
}

// PruneCandidates is pruneCandidates under the lock.
func (s *Session) PruneCandidates(keepTurns int) []PruneCandidate {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pruneCandidates(keepTurns)
}

// Prune drops the messages in notes (id -> what it was) from the model's
// context. Ids that are not candidates are ignored. The transcript keeps the
// originals. Returns how many were pruned and roughly how many tokens that frees.
func (s *Session) Prune(notes map[int]string, keepTurns int) (count, freed int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.pruneCandidates(keepTurns) {
		note, ok := notes[c.ID]
		if !ok {
			continue
		}
		note = strings.Join(strings.Fields(note), " ")
		if r := []rune(note); len(r) > 200 {
			note = string(r[:200]) + "…"
		}
		if note == "" {
			note = "no longer needed"
		}
		s.Messages[c.ID].Pruned = note
		count++
		freed += max(0, c.size()-len(prunedText(c.ID, note))) / 4
	}
	if count > 0 {
		// Claude Code keeps its own copy of the conversation, which cannot be
		// edited: the next turn starts a new one from the pruned transcript.
		s.ClaudeSessionID, s.ClaudeUpTo, s.ClaudeSystem = "", 0, ""
	}
	return count, freed
}

// PrunedArgs replaces the arguments of a call whose result was pruned.
const PrunedArgs = `{"pruned":"see the result"}`

func prunedText(id int, note string) string {
	return fmt.Sprintf("[pruned: %s. The recall tool returns the original, id %d]", strings.TrimRight(note, "."), id)
}

// applyPruned replaces pruned messages with their notes. msgs is the caller's
// own copy, but its ToolCalls slices are still shared with the session.
func applyPruned(msgs []Message) {
	for i := range msgs {
		if msgs[i].Pruned == "" {
			continue
		}
		if msgs[i].Role == RoleTool {
			if j, k, ok := callOf(msgs, i); ok && len(msgs[j].ToolCalls[k].Function.Arguments) > 200 {
				calls := append([]ToolCall(nil), msgs[j].ToolCalls...)
				calls[k].Function.Arguments = PrunedArgs
				msgs[j].ToolCalls = calls
			}
		}
		msgs[i].Content = prunedText(i, msgs[i].Pruned)
	}
}

// Recall returns the original of a pruned message.
func (s *Session) Recall(id int) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id < 0 || id >= len(s.Messages) || s.Messages[id].Pruned == "" {
		return "", false
	}
	out := s.Messages[id].Content
	if s.Messages[id].Role == RoleTool {
		if j, k, ok := callOf(s.Messages, id); ok {
			f := s.Messages[j].ToolCalls[k].Function
			out = "Call: " + f.Name + " " + f.Arguments + "\n\nResult:\n" + out
		}
	}
	return out, true
}

// HasPruned reports whether anything has been pruned.
func (s *Session) HasPruned() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.Messages {
		if m.Pruned != "" {
			return true
		}
	}
	return false
}

// Claude Code owns the model loop, so a result's place in the transcript is
// not known yet when it is handed over. On loc each result instead
// ends with a number of its own, which is how the model refers to it.
var refTag = regexp.MustCompile(`\[message_id: (\d+)\]\s*$`)

// TagResult appends the next message id to a tool result.
func (s *Session) TagResult(out string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.LastRef++
	return fmt.Sprintf("%s\n\n[message_id: %d]", out, s.LastRef)
}

// MarkRefs records message ids the model no longer needs. The agent
// decides when to prune them.
func (s *Session) MarkRefs(ids []int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		if id < 1 || id > s.LastRef {
			continue
		}
		if s.Marked == nil {
			s.Marked = map[int]bool{}
		}
		s.Marked[id] = true
	}
}

// markedNotes are the marked results still in the context, with their notes.
// The model named them itself, so recent turns are not off limits. Callers
// hold s.mu.
func (s *Session) markedNotes() map[int]string {
	notes := map[int]string{}
	for _, c := range s.pruneCandidates(0) {
		m := refTag.FindStringSubmatch(c.Content)
		if c.Role != RoleTool || m == nil {
			continue
		}
		if ref, _ := strconv.Atoi(m[1]); s.Marked[ref] {
			notes[c.ID] = c.Name + " result marked as no longer needed"
		}
	}
	return notes
}

// TouchCache records that the prompt cache was just used.
func (s *Session) TouchCache() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.CacheAt = time.Now()
}

// CacheAge is the time since the prompt cache was last used.
func (s *Session) CacheAge() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Since(s.CacheAt)
}

// HasMarked reports whether marked results are waiting to be pruned.
func (s *Session) HasMarked() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.Marked) > 0 && len(s.markedNotes()) > 0
}

// PruneMarkedRefs prunes the marked results. It returns the text now sent in
// place of each, by tool call id, and roughly how many tokens that frees.
func (s *Session) PruneMarkedRefs() (texts map[string]string, freed int) {
	s.mu.Lock()
	notes := s.markedNotes()
	texts = map[string]string{}
	for id, note := range notes {
		texts[s.Messages[id].ToolCallID] = prunedText(id, note)
	}
	s.mu.Unlock()
	_, freed = s.Prune(notes, 0)
	return texts, freed
}

// RestoreClaude keeps a Claude Code conversation that Prune let go of, once the
// same messages were pruned in its own copy.
func (s *Session) RestoreClaude(id string, upTo int, print string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ClaudeSessionID, s.ClaudeUpTo, s.ClaudeSystem = id, upTo, print
}
