package server

import (
	"time"

	"github.com/helios-live/blocks/core/internal/agent"
)

// autosaveEvery bounds how much streamed text a crash can lose. Quitting loses
// none: Flush saves on the way out.
const autosaveEvery = 2 * time.Second

// persist saves the session as it stands, mid-turn included. A closed tab is
// left alone: its file may have been deleted.
func (st *sessionState) persist() {
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return
	}
	st.sess.SetQueued(st.queue)
	st.mu.Unlock()
	st.sess.Save(sessionDir())
}

// record mirrors a turn's event into the session's draft. It reports whether
// anything changed, and whether it is a step worth saving at once.
func (st *sessionState) record(ev agent.Event) (changed, step bool) {
	switch ev.Type {
	case "token":
		st.sess.DraftText(ev.Text)
	case "reasoning":
		st.sess.DraftReasoning(ev.Text)
	case "tool_output":
		st.sess.DraftOutputChunk(ev.CallID, ev.Text)
	case "tool_call":
		st.sess.DraftCall(ev.CallID, ev.Tool, ev.Args)
		return true, true
	case "tool_result":
		st.sess.DraftResult(ev.CallID, ev.Text, ev.DurationMS)
		return true, true
	case "thinking", "answered", "todos", "pruned":
		// "thinking" follows every message the agent adds to the transcript.
		return true, true
	default:
		return false, false
	}
	return true, false
}

// autosave saves the session while a turn runs: at once after each step, and
// every autosaveEvery while text streams. stop ends it and waits for it.
func (st *sessionState) autosave() (record func(agent.Event), stop func()) {
	dirty, now := make(chan struct{}, 1), make(chan struct{}, 1)
	quit, done := make(chan struct{}), make(chan struct{})
	signal := func(c chan struct{}) {
		select {
		case c <- struct{}{}:
		default:
		}
	}
	go func() {
		defer close(done)
		tick := time.NewTicker(autosaveEvery)
		defer tick.Stop()
		for {
			select {
			case <-quit:
				return
			case <-now:
				st.persist()
			case <-tick.C:
				select {
				case <-dirty:
					st.persist()
				default:
				}
			}
		}
	}()
	record = func(ev agent.Event) {
		changed, step := st.record(ev)
		switch {
		case step:
			signal(now)
		case changed:
			signal(dirty)
		}
	}
	return record, func() { close(quit); <-done }
}

// Flush saves every running session. Called when the app quits.
func (s *Server) Flush() {
	s.mu.Lock()
	var live []*sessionState
	for _, st := range s.sessions {
		live = append(live, st)
	}
	s.mu.Unlock()
	for _, st := range live {
		st.mu.Lock()
		running := st.running
		st.mu.Unlock()
		if running {
			st.sess.Touch()
			st.persist()
		}
	}
}
