package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
)

type EditTool struct{}

func (EditTool) Name() string { return "edit" }
func (EditTool) Description() string {
	return "Replace an exact string in a file. old_string must appear exactly once unless replace_all is true."
}
func (EditTool) Schema() json.RawMessage {
	return mustSchema(`{
		"type":"object",
		"properties":{
			"path":{"type":"string","description":"File path relative to project root."},
			"old_string":{"type":"string","description":"Exact text to replace."},
			"new_string":{"type":"string","description":"Replacement text."},
			"replace_all":{"type":"boolean","description":"Replace every occurrence."}
		},
		"required":["path","old_string","new_string"]
	}`)
}

func (EditTool) Run(ctx context.Context, root string, args json.RawMessage) Result {
	var a EditArgs
	if err := decode(args, &a); err != nil {
		return Result{Output: err.Error(), Error: true}
	}
	abs, err := resolveWritePath(ctx, root, a.Path)
	if err != nil {
		return Result{Output: err.Error(), Error: true}
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return Result{Output: err.Error(), Error: true}
	}
	out, count, err := ApplyEdit(string(data), a)
	if err != nil {
		return Result{Output: err.Error(), Error: true}
	}
	if err := os.WriteFile(abs, []byte(out), 0o644); err != nil {
		return Result{Output: err.Error(), Error: true}
	}
	return Result{
		Output: fmt.Sprintf("edited %s (%d replacement(s))", a.Path, count),
		Diff:   lineDiff(string(data), out),
	}
}
