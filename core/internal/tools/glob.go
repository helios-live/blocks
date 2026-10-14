package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
)

type GlobTool struct{}

func (GlobTool) Name() string { return "glob" }
func (GlobTool) Description() string {
	return "Find files matching a glob pattern (supports **), newest first. Returns paths relative to project root."
}
func (GlobTool) Schema() json.RawMessage {
	return mustSchema(`{
		"type":"object",
		"properties":{
			"pattern":{"type":"string","description":"Glob pattern, e.g. **/*.go"},
			"path":{"type":"string","description":"Directory to search (default project root)."},
			"limit":{"type":"integer","description":"Max results (default 200)."}
		},
		"required":["pattern"]
	}`)
}

var skipDirs = map[string]bool{
	".git": true, "node_modules": true, ".dart_tool": true, "build": true,
	".idea": true, ".vscode": true, "vendor": true, "dist": true,
}

func (GlobTool) Run(ctx context.Context, root string, args json.RawMessage) Result {
	var a struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
		Limit   int    `json:"limit"`
	}
	if err := decode(args, &a); err != nil {
		return Result{Output: err.Error(), Error: true}
	}
	if a.Limit <= 0 {
		a.Limit = 200
	}
	base := root
	var err error
	if a.Path != "" {
		base, err = resolveReadPath(ctx, root, a.Path)
		if err != nil {
			return Result{Output: err.Error(), Error: true}
		}
	}
	rootAbs, err := filepath.Abs(base)
	if err != nil {
		return Result{Output: err.Error(), Error: true}
	}
	if !doublestar.ValidatePattern(a.Pattern) {
		return Result{Output: "invalid pattern", Error: true}
	}

	type entry struct {
		rel string
		mod int64
	}
	var found []entry
	err = filepath.WalkDir(rootAbs, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		rel, rerr := filepath.Rel(rootAbs, p)
		if rerr != nil {
			return nil
		}
		ok, merr := doublestar.Match(a.Pattern, filepath.ToSlash(rel))
		if merr != nil || !ok {
			return nil
		}
		var mod int64
		if info, ierr := d.Info(); ierr == nil {
			mod = info.ModTime().Unix()
		}
		found = append(found, entry{filepath.ToSlash(rel), mod})
		return nil
	})
	if err != nil {
		return Result{Output: err.Error(), Error: true}
	}
	sort.Slice(found, func(i, j int) bool { return found[i].mod > found[j].mod })
	var b strings.Builder
	for i, e := range found {
		if i >= a.Limit {
			fmt.Fprintf(&b, "... (%d more)\n", len(found)-a.Limit)
			break
		}
		b.WriteString(e.rel)
		b.WriteByte('\n')
	}
	if b.Len() == 0 {
		return Result{Output: "(no matches)"}
	}
	return Result{Output: b.String()}
}
