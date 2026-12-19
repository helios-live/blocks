package server

import (
	"context"
	"fmt"
	"sync"

	"github.com/helios-live/blocks/core/internal/agent"
)

// broker mediates permission escalations between the agent and the UI.
type broker struct {
	mu      sync.Mutex
	pending map[string]chan agent.PermitResponse
	nextID  int
}

func newBroker() *broker {
	return &broker{pending: map[string]chan agent.PermitResponse{}}
}

// Request blocks until the UI responds or ctx is cancelled.
func (b *broker) Request(ctx context.Context, req agent.PermitRequest) (agent.PermitResponse, error) {
	ch := make(chan agent.PermitResponse, 1)
	b.mu.Lock()
	id := req.ID
	if id == "" {
		b.nextID++
		id = fmt.Sprintf("perm_%d", b.nextID)
	}
	b.pending[id] = ch
	b.mu.Unlock()

	select {
	case <-ctx.Done():
		b.mu.Lock()
		delete(b.pending, id)
		b.mu.Unlock()
		return agent.PermitResponse{}, ctx.Err()
	case resp := <-ch:
		return resp, nil
	}
}

func (b *broker) resolve(id string, resp agent.PermitResponse) bool {
	b.mu.Lock()
	ch, ok := b.pending[id]
	if ok {
		delete(b.pending, id)
	}
	b.mu.Unlock()
	if !ok {
		return false
	}
	ch <- resp
	return true
}

func (b *broker) cancelAll() {
	b.mu.Lock()
	for id, ch := range b.pending {
		close(ch)
		delete(b.pending, id)
	}
	b.mu.Unlock()
}
