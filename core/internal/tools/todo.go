package tools

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/helios-live/blocks/core/internal/session"
)

// TodoTool lets the model publish and update the session's task list. Each call
// replaces the whole list (Claude-Code style), which is idempotent and avoids
// the model having to diff. The tool owns the session so the write and the
// resulting event are authoritative in one place.
type TodoTool struct {
	Sess *session.Session
}

func NewTodoTool(sess *session.Session) *TodoTool { return &TodoTool{Sess: sess} }

func (*TodoTool) Name() string { return "todo" }
func (*TodoTool) Description() string {
	return "Publish or update the task list for the current session. Send the FULL list every call; it replaces the previous list. Use it by default for any work that will take more than about 10 seconds (more than one or two tool calls, any edit, build, or test run), calling it before starting: keep exactly one item in_progress, mark items completed as you finish them, and do not re-list finished work."
}
func (*TodoTool) Schema() json.RawMessage {
	return mustSchema(`{
		"type":"object",
		"properties":{
			"todos":{
				"type":"array",
				"description":"The complete task list, in order. Replaces the previous list.",
				"items":{
					"type":"object",
					"properties":{
						"content":{"type":"string","description":"Imperative description of the task."},
						"status":{"type":"string","enum":["pending","in_progress","completed"],"description":"Task state. At most one task may be in_progress."},
						"activeForm":{"type":"string","description":"Present-continuous label shown while in_progress, e.g. \"Running tests\"."}
					},
					"required":["content","status"]
				}
			}
		},
		"required":["todos"]
	}`)
}

func (t *TodoTool) Run(ctx context.Context, root string, args json.RawMessage) Result {
	var a struct {
		Todos []session.Todo `json:"todos"`
	}
	if err := decode(args, &a); err != nil {
		return Result{Output: err.Error(), Error: true}
	}
	if t.Sess == nil {
		return Result{Output: "no session bound to todo tool", Error: true}
	}
	t.Sess.SetTodos(a.Todos)
	return Result{Output: summarizeTodos(t.Sess.TodosSnapshot())}
}

// summarizeTodos renders a short, model-facing status line for the list.
func summarizeTodos(todos []session.Todo) string {
	if len(todos) == 0 {
		return "task list cleared"
	}
	done, inProgress, pending := 0, 0, 0
	for _, t := range todos {
		switch t.Status {
		case session.TodoCompleted:
			done++
		case session.TodoInProgress:
			inProgress++
		default:
			pending++
		}
	}
	return fmt.Sprintf("%d todos (%d done, %d in progress, %d pending)", len(todos), done, inProgress, pending)
}
