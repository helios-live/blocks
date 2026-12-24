package session

import (
	"strings"
	"unicode/utf8"
)

// maxDraftOutput caps the live output kept per running call; the newest is kept.
const maxDraftOutput = 64 * 1024

const interruptedNote = "[interrupted before this finished]"

// Draft is the part of a running turn that has not reached Messages yet: the
// reply being streamed and the calls being run. It is saved with the session,
// so quitting mid-turn loses nothing the user could already see.
type Draft struct {
	Text      string                  `json:"text,omitempty"`
	Reasoning string                  `json:"reasoning,omitempty"`
	Calls     []ToolCall              `json:"calls,omitempty"`
	Outputs   map[string]*DraftOutput `json:"outputs,omitempty"` // by call id
}

// DraftOutput is what a call has printed so far, or its result once Done.
type DraftOutput struct {
	Text       string  `json:"text,omitempty"`
	Done       bool    `json:"done,omitempty"`
	DurationMS float64 `json:"duration_ms,omitempty"`
}

// draft returns the draft, creating it. Callers hold s.mu.
func (s *Session) draft() *Draft {
	if s.Draft == nil {
		s.Draft = &Draft{}
	}
	return s.Draft
}

// output returns a call's draft output, creating it. Callers hold s.mu.
func (s *Session) output(callID string) *DraftOutput {
	d := s.draft()
	if d.Outputs == nil {
		d.Outputs = map[string]*DraftOutput{}
	}
	o := d.Outputs[callID]
	if o == nil {
		o = &DraftOutput{}
		d.Outputs[callID] = o
	}
	return o
}

// DraftText adds streamed answer text.
func (s *Session) DraftText(t string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.draft().Text += t
}

// DraftReasoning adds streamed thinking.
func (s *Session) DraftReasoning(t string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.draft().Reasoning += t
}

// DraftCall records a call that started, unless this turn's messages already
// hold it (the provider path appends the assistant message before running it).
func (s *Session) DraftCall(id, name, args string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.Messages) - 1; i >= 0 && s.Messages[i].Role != RoleUser; i-- {
		for _, c := range s.Messages[i].ToolCalls {
			if c.ID == id {
				return
			}
		}
	}
	d := s.draft()
	d.Calls = append(d.Calls, ToolCall{ID: id, Type: "function", Function: ToolCallFunc{Name: name, Arguments: args}})
}

// DraftOutputChunk adds live output of a running call.
func (s *Session) DraftOutputChunk(callID, chunk string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.output(callID)
	if o.Done {
		return
	}
	o.Text += chunk
	if cut := len(o.Text) - maxDraftOutput; cut > 0 {
		for cut < len(o.Text) && !utf8.RuneStart(o.Text[cut]) {
			cut++
		}
		o.Text = o.Text[cut:]
	}
}

// DraftResult records a finished call's result.
func (s *Session) DraftResult(callID, text string, ms float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	*s.output(callID) = DraftOutput{Text: text, Done: true, DurationMS: ms}
}

// ClearDraft drops the draft of a turn that completed.
func (s *Session) ClearDraft() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Draft = nil
}

// SetQueued records the messages waiting for the running turn.
func (s *Session) SetQueued(q []Prompt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Queued = append([]Prompt(nil), q...)
}

// Settle turns whatever an interrupted turn left behind into ordinary
// messages: the draft, a result for every call that never got one (providers
// reject a transcript without it), then the messages still queued. It reports
// whether anything changed.
func (s *Session) Settle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.Draft
	s.Draft = nil
	before := len(s.Messages)
	outputs := map[string]*DraftOutput{}
	if d != nil {
		if d.Outputs != nil {
			outputs = d.Outputs
		}
		// Results still owed to the last saved message go ahead of the draft.
		s.closeCalls(outputs)
		if strings.TrimSpace(d.Text) != "" || strings.TrimSpace(d.Reasoning) != "" || len(d.Calls) > 0 {
			m := Message{Role: RoleAssistant, Content: d.Text, Reasoning: d.Reasoning}
			// Claude Code call ids restart every turn; make them unique here.
			suffix := "_" + newID()
			for _, c := range d.Calls {
				if o := outputs[c.ID]; o != nil {
					outputs[c.ID+suffix] = o
				}
				c.ID += suffix
				m.ToolCalls = append(m.ToolCalls, c)
			}
			s.Messages = append(s.Messages, m)
		}
	}
	s.closeCalls(outputs)
	for _, p := range s.Queued {
		if !p.Empty() {
			s.Messages = append(s.Messages, Message{Role: RoleUser, Content: p.Text, Images: p.Images})
		}
	}
	changed := d != nil || len(s.Queued) > 0 || len(s.Messages) != before
	s.Queued = nil
	return changed
}

// closeCalls appends a result for each call of the last assistant message that
// has none. Only a transcript ending in that message and its results is
// touched. Callers hold s.mu.
func (s *Session) closeCalls(outputs map[string]*DraftOutput) {
	have := map[string]bool{}
	i := len(s.Messages) - 1
	for ; i >= 0 && s.Messages[i].Role == RoleTool; i-- {
		have[s.Messages[i].ToolCallID] = true
	}
	if i < 0 || s.Messages[i].Role != RoleAssistant {
		return
	}
	for _, c := range s.Messages[i].ToolCalls {
		if have[c.ID] {
			continue
		}
		m := Message{Role: RoleTool, ToolCallID: c.ID, Name: c.Function.Name, Content: interruptedNote}
		if o := outputs[c.ID]; o != nil {
			m.DurationMS = o.DurationMS
			if o.Done {
				m.Content = o.Text
			} else if o.Text != "" {
				m.Content = strings.TrimRight(o.Text, "\n") + "\n" + interruptedNote
			}
		}
		s.Messages = append(s.Messages, m)
	}
}
