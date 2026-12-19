package server

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/helios-live/blocks/core/internal/agent"
	"github.com/helios-live/blocks/core/internal/tools"
)

// The js tool's background jobs (loc's exec(cmd, {background: true})), as
// the UI shows them: chips under the call that started them, the jobs
// button in the composer, and a card when one ends and wakes the session.

const maxLocJobs = 50 // kept per session, newest win

// locJobHost is the js tool's host for one call's jobs.
func (st *sessionState) locJobHost(callID string) *tools.JobHost {
	return &tools.JobHost{
		CallID: callID,
		Wake: func(id int, text string) {
			st.mu.Lock()
			j := st.findJob(id)
			byUser := j != nil && j.ByUser
			st.mu.Unlock()
			if !byUser { // the user stopped it: nothing to tell the agent now
				go wake(st, text)
			}
		},
		Update: st.updateJob,
	}
}

func (st *sessionState) findJob(id int) *tools.LocJob { // under st.mu
	for i := len(st.ljobs) - 1; i >= 0; i-- {
		if st.ljobs[i].ID == id {
			return &st.ljobs[i]
		}
	}
	return nil
}

func (st *sessionState) updateJob(j tools.LocJob) {
	st.mu.Lock()
	old := st.findJob(j.ID)
	switch {
	case old != nil && !(j.State == "running" && old.State != "running"):
		j.ByUser = old.ByUser
		*old = j
	default: // new, or a restarted JS context reusing an id
		if old != nil {
			for i := range st.ljobs {
				if &st.ljobs[i] == old {
					st.ljobs = append(st.ljobs[:i], st.ljobs[i+1:]...)
					break
				}
			}
		}
		st.ljobs = append(st.ljobs, j)
		if len(st.ljobs) > maxLocJobs {
			st.ljobs = st.ljobs[len(st.ljobs)-maxLocJobs:]
		}
	}
	st.mu.Unlock()
	st.broadcastJobs()
}

func (st *sessionState) broadcastJobs() {
	st.mu.Lock()
	snap := append([]tools.LocJob{}, st.ljobs...)
	st.mu.Unlock()
	events.broadcast(agent.Event{Type: "jobs", SessionID: st.sess.ID, Jobs: snap})
}

// handleJobStop stops a running job from the UI: {session_id, id}.
func (s *Server) handleJobStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		SessionID string `json:"session_id"`
		ID        int    `json:"id"`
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
	st.mu.Lock()
	j := st.findJob(body.ID)
	pid := 0
	if j != nil && j.State == "running" {
		j.ByUser = true
		pid = j.Pid
	}
	st.mu.Unlock()
	if pid == 0 {
		writeJSON(w, map[string]any{"ok": false, "error": "not running"})
		return
	}
	tools.StopLocJob(pid)
	st.broadcastJobs()
	writeJSON(w, map[string]any{"ok": true})
}

// handleJobOutput returns the end of a job's output:
// ?session_id=&id=
func (s *Server) handleJobOutput(w http.ResponseWriter, r *http.Request) {
	st, _ := s.getState(r.URL.Query().Get("session_id"))
	if st == nil {
		http.Error(w, "no session", http.StatusBadRequest)
		return
	}
	id, _ := strconv.Atoi(r.URL.Query().Get("id"))
	st.mu.Lock()
	j := st.findJob(id)
	path := ""
	if j != nil {
		path = j.Log
	}
	st.mu.Unlock()
	if j == nil {
		http.Error(w, "no job", http.StatusNotFound)
		return
	}
	writeJSON(w, map[string]any{"output": tools.LocJobTail(path, 32<<10)})
}
