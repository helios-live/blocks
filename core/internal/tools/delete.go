package tools

import (
	"context"
	"encoding/json"
	"os"
)

type DeleteTool struct{}

func (DeleteTool) Name() string { return "delete" }
func (DeleteTool) Description() string {
	return "Delete a file, or a directory and its contents. Use with care."
}
func (DeleteTool) Schema() json.RawMessage {
	return mustSchema(`{
		"type":"object",
		"properties":{
			"path":{"type":"string","description":"File or directory path relative to project root."},
			"recursive":{"type":"boolean","description":"Required true to delete a non-empty directory."}
		},
		"required":["path"]
	}`)
}

func (DeleteTool) Run(ctx context.Context, root string, args json.RawMessage) Result {
	var a struct {
		Path      string `json:"path"`
		Recursive bool   `json:"recursive"`
	}
	if err := decode(args, &a); err != nil {
		return Result{Output: err.Error(), Error: true}
	}
	abs, err := resolveWritePath(ctx, root, a.Path)
	if err != nil {
		return Result{Output: err.Error(), Error: true}
	}
	info, err := os.Stat(abs)
	if err != nil {
		return Result{Output: err.Error(), Error: true}
	}
	if info.IsDir() {
		if !a.Recursive {
			return Result{Output: "refusing to delete directory without recursive=true", Error: true}
		}
		if err := os.RemoveAll(abs); err != nil {
			return Result{Output: err.Error(), Error: true}
		}
		return Result{Output: "deleted directory " + a.Path}
	}
	if err := os.Remove(abs); err != nil {
		return Result{Output: err.Error(), Error: true}
	}
	return Result{Output: "deleted " + a.Path}
}
