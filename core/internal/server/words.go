package server

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
)

var wordRe = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]{2,}`)

var wordSkipDirs = map[string]bool{
	".git": true, "node_modules": true, ".dart_tool": true, "build": true,
	".idea": true, ".vscode": true, "vendor": true, "dist": true,
	".next": true, "target": true, "__pycache__": true, ".venv": true,
	"Pods": true, ".gradle": true, "out": true, "coverage": true,
}

// BuildWords extracts the most frequent identifier-like words from a project
// so the composer can offer inline completion. Bounded in files and bytes so
// it stays fast on large trees.
func BuildWords(root string, max int) []string {
	if root == "" || max <= 0 {
		return nil
	}
	counts := map[string]int{}
	var files int
	var scanned int64
	filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != root && wordSkipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if files >= 2000 || scanned >= 8<<20 {
			return filepath.SkipAll
		}
		info, err := d.Info()
		if err != nil || info.Size() > 256<<10 {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil || isBinary(b) {
			return nil
		}
		scanned += int64(len(b))
		files++
		for _, w := range wordRe.FindAllString(string(b), -1) {
			counts[w]++
		}
		return nil
	})

	type kv struct {
		w string
		n int
	}
	list := make([]kv, 0, len(counts))
	for w, n := range counts {
		if len(w) < 3 || len(w) > 40 {
			continue
		}
		list = append(list, kv{w, n})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].n != list[j].n {
			return list[i].n > list[j].n
		}
		if len(list[i].w) != len(list[j].w) {
			return len(list[i].w) > len(list[j].w)
		}
		return list[i].w < list[j].w
	})
	if len(list) > max {
		list = list[:max]
	}
	out := make([]string, len(list))
	for i, e := range list {
		out[i] = e.w
	}
	return out
}

func isBinary(b []byte) bool {
	n := len(b)
	if n > 8000 {
		n = 8000
	}
	for i := 0; i < n; i++ {
		if b[i] == 0 {
			return true
		}
	}
	return false
}
