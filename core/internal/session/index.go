package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// indexFile holds the summaries List needs, so it does not have to decode
// every transcript. It has no .json suffix: it is not a session. Deleting it
// is safe, the next List rebuilds it.
const indexFile = ".index"

// indexEntry is one session file's summary, valid while the file keeps the
// same size and modification time. A corrupt file is kept with an empty
// Meta.ID so it is not decoded again.
type indexEntry struct {
	Size  int64     `json:"size"`
	MTime time.Time `json:"mtime"`
	Meta  Meta      `json:"meta"`
}

var (
	indexMu sync.Mutex
	indexes = map[string]map[string]indexEntry{} // dir -> file name -> entry
)

// List returns stored sessions, newest-activity first. Corrupt files are
// skipped. Only files changed since the last call are read.
func List(dir string) []Meta {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []Meta{}
	}
	indexMu.Lock()
	defer indexMu.Unlock()
	old, ok := indexes[dir]
	if !ok {
		old = readIndex(dir)
	}
	index := make(map[string]indexEntry, len(entries))
	changed := false
	out := []Meta{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		// Stat before reading: a save in between then only costs a re-read.
		info, err := e.Info()
		if err != nil {
			continue
		}
		en, ok := old[name]
		if !ok || en.Size != info.Size() || !en.MTime.Equal(info.ModTime()) {
			meta, err := readMeta(filepath.Join(dir, name))
			if err != nil {
				continue
			}
			en = indexEntry{Size: info.Size(), MTime: info.ModTime(), Meta: meta}
			changed = true
		}
		index[name] = en
		if en.Meta.ID != "" {
			out = append(out, en.Meta)
		}
	}
	indexes[dir] = index
	if changed || len(index) != len(old) {
		writeIndex(dir, index)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastActive.After(out[j].LastActive) })
	return out
}

// readMeta summarizes a session file. An undecodable file gives an empty Meta;
// only a failed read is an error.
func readMeta(path string) (Meta, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Meta{}, err
	}
	var s Session
	if json.Unmarshal(data, &s) != nil || s.ID == "" {
		return Meta{}, nil
	}
	return metaOf(&s), nil
}

func readIndex(dir string) map[string]indexEntry {
	index := map[string]indexEntry{}
	data, err := os.ReadFile(filepath.Join(dir, indexFile))
	if err != nil || json.Unmarshal(data, &index) != nil || index == nil {
		return map[string]indexEntry{}
	}
	return index
}

// writeIndex replaces the index atomically. Failing is harmless: the next
// start reads the sessions again.
func writeIndex(dir string, index map[string]indexEntry) {
	data, err := json.Marshal(index)
	if err != nil {
		return
	}
	f, err := os.CreateTemp(dir, indexFile+".*.tmp") // created 0600
	if err != nil {
		return
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), filepath.Join(dir, indexFile))
	}
	if err != nil {
		os.Remove(f.Name())
	}
}
