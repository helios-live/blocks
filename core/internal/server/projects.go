package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Project groups sessions that share a folder, with user-editable metadata.
type Project struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Root       string    `json:"root"`
	Notes      string    `json:"notes,omitempty"`
	Pinned     []string  `json:"pinned,omitempty"` // always-injected context files
	CreatedAt  time.Time `json:"created_at"`
	LastOpened time.Time `json:"last_opened"`
}

type projectStore struct {
	mu       sync.Mutex
	projects []Project
}

func projectsPath() (string, error) {
	dir, err := osUserConfigDir()
	if err != nil || dir == "" {
		return "", err
	}
	return filepath.Join(dir, "projects.json"), nil
}

func loadProjects() *projectStore {
	st := &projectStore{}
	p, err := projectsPath()
	if err != nil {
		return st
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return st
	}
	_ = json.Unmarshal(data, &st.projects)
	return st
}

func (ps *projectStore) save() error {
	p, err := projectsPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(ps.projects, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(p, data, 0o600)
}

// list returns a copy, newest-opened first.
func (ps *projectStore) list() []Project {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	out := append([]Project{}, ps.projects...)
	sort.Slice(out, func(i, j int) bool { return out[i].LastOpened.After(out[j].LastOpened) })
	return out
}

func (ps *projectStore) byID(id string) (Project, bool) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	for _, p := range ps.projects {
		if p.ID == id {
			return p, true
		}
	}
	return Project{}, false
}

func (ps *projectStore) byRoot(root string) (Project, bool) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	for _, p := range ps.projects {
		if p.Root == root {
			return p, true
		}
	}
	return Project{}, false
}

func (ps *projectStore) upsert(p Project) Project {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	for i := range ps.projects {
		if ps.projects[i].ID == p.ID {
			ps.projects[i] = p
			_ = ps.save()
			return p
		}
	}
	if p.CreatedAt.IsZero() {
		p.CreatedAt = time.Now()
	}
	p.LastOpened = time.Now()
	ps.projects = append(ps.projects, p)
	_ = ps.save()
	return p
}

func (ps *projectStore) remove(id string) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	out := ps.projects[:0]
	for _, p := range ps.projects {
		if p.ID != id {
			out = append(out, p)
		}
	}
	ps.projects = out
	_ = ps.save()
}

// ensureForRoot returns the project for a folder, creating one (named after the
// folder) if none exists. This is what groups sessions automatically.
func (ps *projectStore) ensureForRoot(root string) Project {
	if p, ok := ps.byRoot(root); ok {
		ps.upsert(p) // bump LastOpened
		return p
	}
	name := filepath.Base(root)
	if name == "" || name == "." || name == string(filepath.Separator) {
		name = root
	}
	return ps.upsert(Project{ID: newToken(), Name: name, Root: root})
}

// seedFromSessions creates projects for any roots present in session metadata
// that predate the projects feature, so nothing is left ungrouped.
func (ps *projectStore) seedFromSessions(roots []string) {
	seen := map[string]bool{}
	for _, p := range ps.list() {
		seen[p.Root] = true
	}
	for _, r := range roots {
		if r == "" || seen[r] {
			continue
		}
		seen[r] = true
		name := filepath.Base(strings.TrimRight(r, string(filepath.Separator)))
		if name == "" || name == "." {
			name = r
		}
		ps.upsert(Project{ID: newToken(), Name: name, Root: r})
	}
}
