package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type GrepTool struct{}

func (GrepTool) Name() string { return "grep" }
func (GrepTool) Description() string {
	return "Search file contents by regular expression. Returns path:line:match."
}
func (GrepTool) Schema() json.RawMessage {
	return mustSchema(`{
		"type":"object",
		"properties":{
			"pattern":{"type":"string","description":"Go/RE2 regular expression."},
			"path":{"type":"string","description":"File or directory to search (default root)."},
			"glob":{"type":"string","description":"Optional filename filter, e.g. *.go"},
			"limit":{"type":"integer","description":"Max bytes (default 10000)."}
		},
		"required":["pattern", "path", "glob", "limit"]
	}`)
}

func (GrepTool) Run(ctx context.Context, root string, args json.RawMessage) Result {
	var a struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
		Glob    string `json:"glob"`
		Limit   int    `json:"limit"`
	}
	if err := decode(args, &a); err != nil {
		return Result{Output: err.Error(), Error: true}
	}

	if (a.Glob == "") {
		return Result{Output: "glob must not be empty", Error: true}
	}

	if (a.Path == "") {
		return Result{Output: "path must not be empty", Error: true}
	}

	if (a.Limit == 0) {
		return Result{Output: "limit must not be empty", Error: true}
	}

	if a.Limit <= 0 || a.Limit > 20000 {
		a.Limit = 10000
	}
	
	re, err := regexp.Compile(a.Pattern)
	if err != nil {
		return Result{Output: err.Error(), Error: true}
	}
	start := root
	if a.Path != "" {
		start, err = resolveReadPath(ctx, root, a.Path)
		if err != nil {
			return Result{Output: err.Error(), Error: true}
		}
	}
	rootAbs, _ := filepath.Abs(root)

	var b strings.Builder
	matches := 0
	walk := func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if matches >= a.Limit {
			return filepath.SkipAll
		}
		if d.IsDir() {
			if skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if a.Glob != "" {
			if ok, _ := filepath.Match(a.Glob, d.Name()); !ok {
				return nil
			}
		}
		f, ferr := os.Open(p)
		if ferr != nil {
			return nil
		}
		defer f.Close()
		rel, _ := filepath.Rel(rootAbs, p)
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
		line := 0
		for sc.Scan() {
			line++
			if re.MatchString(sc.Text()) {
				txt := sc.Text()
				matches += len(txt)
				if matches >= a.Limit {
					return filepath.SkipAll
				}
				fmt.Fprintf(&b, "%s:%d:%s\n", filepath.ToSlash(rel), line, txt)
			}
		}
		return nil
	}
	if info, statErr := os.Stat(start); statErr == nil && !info.IsDir() {
		filepath.WalkDir(filepath.Dir(start), func(p string, d os.DirEntry, err error) error {
			if p == start {
				return walk(p, d, err)
			}
			return nil
		})
	} else {
		filepath.WalkDir(start, walk)
	}
	if b.Len() == 0 {
		return Result{Output: "(no matches)"}
	}
	return Result{Output: b.String()}
}
