package tools

import (
	"context"
	"encoding/json"

	"github.com/helios-live/blocks/core/internal/session"
)

// RecallTool returns the original of a message pruned from the model's
// context. It is offered only once something has been pruned.
type RecallTool struct {
	Sess *session.Session
}

func NewRecallTool(sess *session.Session) *RecallTool { return &RecallTool{Sess: sess} }

func (*RecallTool) Name() string { return "recall" }
func (*RecallTool) Description() string {
	return "Return the original of a pruned message. Pruned messages appear as \"[pruned: ... id N]\"; pass that N."
}
func (*RecallTool) Schema() json.RawMessage {
	return mustSchema(`{"type":"object","properties":{"id":{"type":"integer","description":"The id in the pruned note."}},"required":["id"]}`)
}

// Hidden keeps the tool out of the model's tool list while there is nothing to recall.
func (t *RecallTool) Hidden() bool { return t.Sess == nil || !t.Sess.HasPruned() }

func (t *RecallTool) Run(ctx context.Context, root string, args json.RawMessage) Result {
	var a struct {
		ID int `json:"id"`
	}
	if err := decode(args, &a); err != nil {
		return Result{Output: err.Error(), Error: true}
	}
	if t.Sess == nil {
		return Result{Output: "no session bound to recall tool", Error: true}
	}
	out, ok := t.Sess.Recall(a.ID)
	if !ok {
		return Result{Output: "no pruned message with that id", Error: true}
	}
	return Result{Output: out}
}
