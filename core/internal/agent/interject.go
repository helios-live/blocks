package agent

import (
	"context"
	"strings"
	"sync"

	"github.com/helios-live/blocks/core/internal/session"
	"github.com/helios-live/blocks/core/internal/tools"
)

// interjection lets the user push a queued message into a running turn
// ("send now") without cancelling it. Like Claude Code: a long-running shell
// command is moved to the background (the model is told how to check on it),
// calls that have not started yet are skipped, and the queued messages are
// delivered right away instead of when the whole turn ends.
type interjection struct {
	mu     sync.Mutex
	urgent bool
	ch     chan struct{} // closed when Interject fires; replaced afterwards
}

var closedCh = func() chan struct{} { c := make(chan struct{}); close(c); return c }()

// Interject asks the running turn to hand control back to the user's queued
// messages as soon as possible.
func (a *Agent) Interject() {
	a.inter.mu.Lock()
	defer a.inter.mu.Unlock()
	a.inter.urgent = true
	if a.inter.ch != nil {
		close(a.inter.ch)
		a.inter.ch = nil
	}
}

// interjectC returns a channel that closes on the next Interject (already
// closed if one is outstanding).
func (a *Agent) interjectC() <-chan struct{} {
	a.inter.mu.Lock()
	defer a.inter.mu.Unlock()
	if a.inter.urgent {
		return closedCh
	}
	if a.inter.ch == nil {
		a.inter.ch = make(chan struct{})
	}
	return a.inter.ch
}

func (a *Agent) interjected() bool {
	a.inter.mu.Lock()
	defer a.inter.mu.Unlock()
	return a.inter.urgent
}

// takeInterject reports and clears an outstanding interjection. Called right
// before the queued messages are delivered.
func (a *Agent) takeInterject() bool {
	a.inter.mu.Lock()
	defer a.inter.mu.Unlock()
	u := a.inter.urgent
	a.inter.urgent = false
	return u
}

// toolContext adds what long-running tools need to cooperate with an
// interjection: the session's background jobs and the interject signal.
func (a *Agent) toolContext(ctx context.Context) context.Context {
	if a.Jobs != nil {
		ctx = tools.WithJobs(ctx, a.Jobs)
	}
	return tools.WithInterject(ctx, a.interjectC())
}

// untilInterject derives a context that is also cancelled by an interjection,
// for waits (like an approval prompt) that should give way to the user.
func (a *Agent) untilInterject(ctx context.Context) (context.Context, context.CancelFunc) {
	c, cancel := context.WithCancel(ctx)
	ch := a.interjectC()
	go func() {
		select {
		case <-ch:
			cancel()
		case <-c.Done():
		}
	}()
	return c, cancel
}

// skipTool records a call that never ran because the user interjected first.
func (a *Agent) skipTool(call session.ToolCall, emit Emit) tools.Result {
	res := tools.Result{
		Output: "Not run: the user sent a new message before this call started. Read it first, then decide whether this call is still needed.",
		Error:  true,
	}
	emit(Event{Type: "tool_call", Tool: call.Function.Name, Args: call.Function.Arguments, CallID: call.ID})
	emit(Event{Type: "tool_result", Tool: call.Function.Name, CallID: call.ID, OK: false, Text: res.Output})
	return res
}

// interjectNote drains the queue into text appended to a tool result. Claude
// Code owns the model loop, so a tool result is the only way to reach it
// mid-turn. Prompts with images cannot travel through a text tool result;
// they are put back and delivered when the turn ends.
func (a *Agent) interjectNote(emit Emit) string {
	if a.DrainQueue == nil {
		return ""
	}
	var texts []string
	held := 0
	for _, p := range a.DrainQueue() {
		if p.Empty() {
			continue
		}
		if len(p.Images) > 0 && a.Requeue != nil {
			a.Requeue(p)
			held++
			continue
		}
		emit(Event{Type: "user", Text: p.Text})
		texts = append(texts, p.Text)
	}
	if len(texts) == 0 && held == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n<user_interjection>\nThe user sent this while you were working. Read it now and adjust before continuing:\n\n")
	b.WriteString(strings.Join(texts, "\n\n---\n\n"))
	if held > 0 {
		b.WriteString("\n\n(The user also sent a message with images; it will arrive when you finish this turn.)")
	}
	b.WriteString("\n</user_interjection>")
	return b.String()
}
