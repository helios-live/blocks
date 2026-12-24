package server

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/helios-live/blocks/core/internal/agent"
	"github.com/helios-live/blocks/core/internal/session"
)

// handlePrune prunes a session's context now: POST /prune {session_id}.
func (s *Server) handlePrune(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		SessionID string `json:"session_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	st, _ := s.getState(body.SessionID)
	if st == nil {
		http.Error(w, "no session", http.StatusBadRequest)
		return
	}
	// Pruning holds the session like a turn does: messages sent meanwhile are
	// queued, and Stop cancels it.
	st.mu.Lock()
	if st.running || st.closed {
		st.mu.Unlock()
		http.Error(w, "The agent is still working", http.StatusConflict)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	st.cancel = cancel
	st.running = true
	st.mu.Unlock()

	events.broadcast(agent.Event{Type: "pruning", SessionID: st.sess.ID})
	p, err := st.agent.Prune(ctx, st.sess)
	if err == nil {
		ev := p.Event()
		ev.SessionID = st.sess.ID
		events.broadcast(ev)
	} else if ctx.Err() == nil {
		events.broadcast(agent.Event{Type: "pruned", SessionID: st.sess.ID, Text: err.Error()})
	}

	st.mu.Lock()
	if ctx.Err() != nil {
		st.queue = nil
	}
	var next *session.Prompt
	if len(st.queue) > 0 {
		q := st.queue[0]
		next, st.queue = &q, st.queue[1:]
	} else {
		st.running = false
		st.cancel = nil
		events.broadcast(agent.Event{Type: "done", SessionID: st.sess.ID})
	}
	st.mu.Unlock()
	st.persist()

	if next != nil {
		events.broadcast(agent.Event{Type: "user", SessionID: st.sess.ID, Text: next.Text, Images: next.Images})
		go func() {
			if err := runTurn(ctx, st, *next); err != nil {
				events.broadcast(agent.Event{Type: "done", SessionID: st.sess.ID})
			}
		}()
	} else {
		defer cancel()
	}
	if err != nil && ctx.Err() == nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "count": p.Count, "freed": p.Freed})
}
