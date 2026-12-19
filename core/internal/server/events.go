package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"

	"github.com/helios-live/blocks/core/internal/agent"
	"github.com/helios-live/blocks/core/internal/orchestrator"
)

// client is one connected SSE consumer. It buffers events so a slow reader
// (e.g. a big burst of streamed tokens) can never cause a control event such as
// an approval request to be lost: token events are coalesced and dropped under
// backpressure, everything else is always queued.
type client struct {
	mu     sync.Mutex
	queue  []agent.Event
	notify chan struct{}
	dead   bool
}

const maxTokenBacklog = 256

func (c *client) push(ev agent.Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dead {
		return
	}
	if ev.Type == "token" || ev.Type == "reasoning" {
		// Merge consecutive streamed increments of the same kind into one
		// queued event so a flood cannot crowd out control events. Drop only
		// if even the merged backlog is huge. Reasoning is coalesced with its
		// own kind (never merged into a token run) so it stays displayable on
		// its own.
		if n := len(c.queue); n > 0 && c.queue[n-1].Type == ev.Type {
			c.queue[n-1].Text += ev.Text
			c.signal()
			return
		}
		if len(c.queue) >= maxTokenBacklog {
			c.signal()
			return
		}
	}
	if ev.Type == "tool_output" {
		// Live command output can arrive in many tiny chunks; merge a run of
		// them for the same call into one event. Never dropped: the client
		// appends chunks, so a gap would corrupt the displayed output.
		if n := len(c.queue); n > 0 {
			last := &c.queue[n-1]
			if last.Type == "tool_output" && last.CallID == ev.CallID && last.SessionID == ev.SessionID {
				last.Text += ev.Text
				c.signal()
				return
			}
		}
	}
	c.queue = append(c.queue, ev)
	c.signal()
}

func (c *client) signal() {
	select {
	case c.notify <- struct{}{}:
	default:
	}
}

func (c *client) pop() (agent.Event, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.queue) == 0 {
		return agent.Event{}, false
	}
	ev := c.queue[0]
	c.queue = c.queue[1:]
	return ev, true
}

// eventHub fans agent events out to connected SSE clients.
type eventHub struct {
	mu      sync.Mutex
	clients map[*client]struct{}
}

var events = &eventHub{clients: map[*client]struct{}{}}

func (h *eventHub) register() *client {
	c := &client{notify: make(chan struct{}, 1)}
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
	return c
}

func (h *eventHub) unregister(c *client) {
	h.mu.Lock()
	if _, ok := h.clients[c]; ok {
		delete(h.clients, c)
	}
	h.mu.Unlock()
	c.mu.Lock()
	c.dead = true
	c.mu.Unlock()
}

func (h *eventHub) broadcast(ev agent.Event) {
	h.mu.Lock()
	clients := make([]*client, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.Unlock()
	for _, c := range clients {
		c.push(ev)
	}
}

// broadcastSubagentSnapshot pushes the orchestrator board to every client so
// the current / paused / done sections re-render without polling.
func (h *eventHub) broadcastSubagentSnapshot(sessionID string, snap orchestrator.Snapshot) {
	h.broadcast(agent.Event{Type: "subagents", SessionID: sessionID, Subagents: &snap})
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	c := events.register()
	defer events.unregister(c)

	// Initial comment opens the stream.
	fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()

	for {
		for {
			ev, ok := c.pop()
			if !ok {
				break
			}
			data, _ := json.Marshal(ev)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, data)
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
			return
		case <-c.notify:
		}
	}
}
