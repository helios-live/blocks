package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
)

type WriteTool struct{}

func (WriteTool) Name() string { return "write" }
func (WriteTool) Description() string {
	return "Create or overwrite a file with the given content. Parent directories are created automatically."
}
func (WriteTool) Schema() json.RawMessage {
	return mustSchema(`{
		"type":"object",
		"properties":{
			"path":{"type":"string","description":"File path relative to project root."},
			"content":{"type":"string","description":"Full file content."}
		},
		"required":["path","content"]
	}`)
}

func (WriteTool) Run(ctx context.Context, root string, args json.RawMessage) Result {
	var a struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := decode(args, &a); err != nil {
		return Result{Output: err.Error(), Error: true}
	}
	abs, err := resolveWritePath(ctx, root, a.Path)
	if err != nil {
		return Result{Output: err.Error(), Error: true}
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return Result{Output: err.Error(), Error: true}
	}
	if err := os.WriteFile(abs, []byte(a.Content), 0o644); err != nil {
		return Result{Output: err.Error(), Error: true}
	}
	return Result{Output: "wrote " + a.Path + " (" + strconv.Itoa(len(a.Content)) + " bytes)"}
}
