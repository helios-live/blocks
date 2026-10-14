package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

type ReadTool struct{}

func (ReadTool) Name() string { return "read" }
func (ReadTool) Description() string {
	return "Read a file from the project. Returns line-numbered content. Use offset/limit for large files."
}
func (ReadTool) Schema() json.RawMessage {
	return mustSchema(`{
		"type":"object",
		"properties":{
			"path":{"type":"string","description":"File path, relative to project root."},
			"offset":{"type":"integer","description":"1-based line to start from."},
			"limit":{"type":"integer","description":"Max lines to return (default 2000)."}
		},
		"required":["path"]
	}`)
}

func (ReadTool) Run(ctx context.Context, root string, args json.RawMessage) Result {
	var a struct {
		Path   string `json:"path"`
		Offset int    `json:"offset"`
		Limit  int    `json:"limit"`
	}
	if err := decode(args, &a); err != nil {
		return Result{Output: err.Error(), Error: true}
	}
	if a.Limit <= 0 {
		a.Limit = 2000
	}
	abs, err := resolveReadPath(ctx, root, a.Path)
	if err != nil {
		return Result{Output: err.Error(), Error: true}
	}
	f, err := os.Open(abs)
	if err != nil {
		return Result{Output: err.Error(), Error: true}
	}
	defer f.Close()

	var b strings.Builder
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	line := 0
	written := 0
	for sc.Scan() {
		line++
		if line < a.Offset {
			continue
		}
		if written >= a.Limit {
			break
		}
		fmt.Fprintf(&b, "%d: %s\n", line, sc.Text())
		written++
	}
	if err := sc.Err(); err != nil {
		return Result{Output: err.Error(), Error: true}
	}
	if written == 0 {
		return Result{Output: "(no lines in range)"}
	}
	return Result{Output: b.String()}
}
