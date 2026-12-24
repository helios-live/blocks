package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// saved stores a session with a title and returns it.
func saved(t *testing.T, dir, title string) *Session {
	t.Helper()
	s := New("/tmp/p")
	s.SetTitle(title)
	if err := s.Save(dir); err != nil {
		t.Fatal(err)
	}
	return s
}

// restart forgets the index held in memory, so the next List reads the file.
func restart(dir string) {
	indexMu.Lock()
	defer indexMu.Unlock()
	delete(indexes, dir)
}

// titles lists dir as id -> title.
func titles(dir string) map[string]string {
	out := map[string]string{}
	for _, m := range List(dir) {
		out[m.ID] = m.Title
	}
	return out
}

func wantTitles(t *testing.T, dir string, want map[string]string) {
	t.Helper()
	got := titles(dir)
	if len(got) != len(want) {
		t.Fatalf("list = %v, want %v", got, want)
	}
	for id, title := range want {
		if got[id] != title {
			t.Fatalf("list = %v, want %v", got, want)
		}
	}
}

// indexed reads the index file, failing if it is not valid.
func indexed(t *testing.T, dir string) map[string]indexEntry {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, indexFile))
	if err != nil {
		t.Fatal(err)
	}
	var index map[string]indexEntry
	if err := json.Unmarshal(data, &index); err != nil {
		t.Fatalf("index file: %v", err)
	}
	return index
}

func TestIndexRereadsOnlyChangedFiles(t *testing.T) {
	dir := t.TempDir()
	a, b := saved(t, dir, "a"), saved(t, dir, "b")
	wantTitles(t, dir, map[string]string{a.ID: "a", b.ID: "b"})

	// Titles that exist only in the index show which files are read again.
	index := indexed(t, dir)
	for name, e := range index {
		e.Meta.Title = "from the index"
		index[name] = e
	}
	writeIndex(dir, index)
	restart(dir)
	a.SetTitle("a, renamed")
	if err := a.Save(dir); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{a.ID: "a, renamed", b.ID: "from the index"}
	wantTitles(t, dir, want)

	// The new summary is in the file too.
	restart(dir)
	wantTitles(t, dir, want)
	if got := indexed(t, dir)[a.ID+".json"].Meta.Title; got != "a, renamed" {
		t.Fatalf("indexed title = %q", got)
	}
}

func TestIndexDropsDeletedFiles(t *testing.T) {
	dir := t.TempDir()
	a, b := saved(t, dir, "a"), saved(t, dir, "b")
	wantTitles(t, dir, map[string]string{a.ID: "a", b.ID: "b"})
	if err := Delete(dir, a.ID); err != nil {
		t.Fatal(err)
	}
	wantTitles(t, dir, map[string]string{b.ID: "b"})
	if index := indexed(t, dir); len(index) != 1 {
		t.Fatalf("index still holds the deleted file: %v", index)
	}

	// Also when it was deleted while blocks was not running.
	restart(dir)
	if err := Delete(dir, b.ID); err != nil {
		t.Fatal(err)
	}
	wantTitles(t, dir, nil)
	if index := indexed(t, dir); len(index) != 0 {
		t.Fatalf("index still holds the deleted file: %v", index)
	}
}

func TestIndexSkipsCorruptFiles(t *testing.T) {
	dir := t.TempDir()
	good, broken := saved(t, dir, "good"), saved(t, dir, "broken")
	path := filepath.Join(dir, broken.ID+".json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{good.ID: "good"}
	wantTitles(t, dir, want)
	// It is remembered as corrupt, and stays out after a restart.
	if e, ok := indexed(t, dir)[broken.ID+".json"]; !ok || e.Meta.ID != "" {
		t.Fatalf("corrupt file's entry = %+v, %v", e, ok)
	}
	restart(dir)
	wantTitles(t, dir, want)

	// Once repaired it is listed again.
	if err := broken.Save(dir); err != nil {
		t.Fatal(err)
	}
	want[broken.ID] = "broken"
	wantTitles(t, dir, want)
}

func TestIndexRebuiltWhenBroken(t *testing.T) {
	for name, content := range map[string]string{
		"cut off":     `{"x.json":{"size":1`,
		"empty":       "",
		"null":        "null",
		"wrong shape": `[1,2]`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			a := saved(t, dir, "a")
			want := map[string]string{a.ID: "a"}
			wantTitles(t, dir, want)
			if err := os.WriteFile(filepath.Join(dir, indexFile), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			restart(dir)
			wantTitles(t, dir, want)
			if e := indexed(t, dir)[a.ID+".json"]; e.Meta.Title != "a" {
				t.Fatalf("rebuilt entry = %+v", e)
			}
		})
	}
}
