package server

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/helios-live/blocks/core/internal/provider"
	"github.com/helios-live/blocks/core/internal/session"
)

// claudeWindow is the context window Claude Code runs its models with.
const claudeWindow = 200_000

// handleContext serves the composer's context popup.
//
// GET /context?session_id=…            → the breakdown, without item bodies
// GET /context?session_id=…&item=<id>  → one item with its exact content
func (s *Server) handleContext(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	st, _ := s.getState(q.Get("session_id"))
	if st == nil {
		http.Error(w, "no session", http.StatusBadRequest)
		return
	}
	backend := s.backendName(st.sess)

	if id := q.Get("item"); id != "" {
		it, ok := st.agent.ContextItemContent(st.sess, backend, id)
		if !ok {
			http.Error(w, "no such item", http.StatusNotFound)
			return
		}
		writeJSON(w, it)
		return
	}

	rep, err := st.agent.ContextReport(st.sess, backend)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	rep.StripContent()
	writeJSON(w, map[string]any{"report": rep, "window": s.contextWindow(r.Context(), backend, rep.Model)})
}

// backendName is the session's provider key.
func (s *Server) backendName(sess *session.Session) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.llmFor(sess).Provider; p != "" {
		return p
	}
	return providerOpenRouter
}

// contextWindow is the model's context length, 0 when unknown (local servers
// do not report one). The OpenRouter catalogue is reused from the Settings
// cache, fetched once when it is empty.
func (s *Server) contextWindow(ctx context.Context, backend, model string) int {
	switch backend {
	case providerClaude, providerLoc:
		return claudeWindow
	case providerLocal:
		return 0
	}
	s.modelsMu.Lock()
	models := s.models
	s.modelsMu.Unlock()
	if models == nil {
		s.mu.Lock()
		baseURL, key := s.cfg.BaseURL, s.cfg.APIKey
		s.mu.Unlock()
		c, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if m, err := provider.NewClient(baseURL, key).ListModels(c); err == nil {
			s.modelsMu.Lock()
			s.models, s.modelsAt = m, time.Now()
			s.modelsMu.Unlock()
			models = m
		}
	}
	// chatModel may add a routing suffix such as ":nitro".
	id, _, _ := strings.Cut(model, ":")
	for _, m := range models {
		if m.ID == model || m.ID == id {
			return m.ContextLength
		}
	}
	return 0
}
