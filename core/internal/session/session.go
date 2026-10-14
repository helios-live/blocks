package session

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

func newID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return time.Now().Format("20060102150405.000000000")
	}
	return hex.EncodeToString(b[:])
}

type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

type Message struct {
	Role       Role       `json:"role"`
	Content    string     `json:"content,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
	// Images are attachments on a user message (pasted screenshots etc.).
	// The provider renders them as multimodal content parts.
	Images []Image `json:"images,omitempty"`
	// DurationMS is how long a tool call ran, on a tool-role message. It is
	// UI metadata only; the provider wire format does not send it.
	DurationMS float64 `json:"duration_ms,omitempty"`
}

// Image is one inline image attachment, base64-encoded.
type Image struct {
	MediaType string `json:"media_type"` // e.g. image/png
	Data      string `json:"data"`       // base64, no data: prefix
}

// DataURL renders the image as a data: URL.
func (i Image) DataURL() string { return "data:" + i.MediaType + ";base64," + i.Data }

// Prompt is one user input: text plus optional image attachments.
type Prompt struct {
	Text   string  `json:"text"`
	Images []Image `json:"images,omitempty"`
}

// Empty reports whether the prompt carries nothing to send.
func (p Prompt) Empty() bool { return strings.TrimSpace(p.Text) == "" && len(p.Images) == 0 }

type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function ToolCallFunc `json:"function"`
}

type ToolCallFunc struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type PermissionDecision struct {
	Tool    string `json:"tool"`
	Args    string `json:"args"`
	CallID  string `json:"call_id,omitempty"`
	Verdict string `json:"verdict"`
	Layer   string `json:"layer"`
	Reason  string `json:"reason"`
}

// Todo status values. Exactly one item may be in progress at a time.
const (
	TodoPending    = "pending"
	TodoInProgress = "in_progress"
	TodoCompleted  = "completed"
)

// maxTodos caps the task list so a runaway model cannot bloat the session file
// or the UI.
const maxTodos = 50

// Todo is a single item in the session's task list.
type Todo struct {
	Content    string `json:"content"`
	Status     string `json:"status"`
	ActiveForm string `json:"activeForm,omitempty"`
}

type Session struct {
	mu         sync.Mutex
	ID         string    `json:"id"`
	Root       string    `json:"root"`
	Title      string    `json:"title,omitempty"`
	ProjectID  string    `json:"project_id,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	LastActive time.Time `json:"last_active"`
	Archived   bool      `json:"archived,omitempty"`
	Messages   []Message `json:"messages"`

	// Todos is the agent's task list for this session, persisted so the plan
	// panel survives app restarts.
	Todos []Todo `json:"todos,omitempty"`

	// ClaudeSessionID is the Claude Code conversation this session resumes when
	// it runs on the Claude subscription. ClaudeUpTo is how many messages that
	// conversation has seen, so turns taken on another provider since can be
	// replayed to it.
	ClaudeSessionID string `json:"claude_session_id,omitempty"`
	ClaudeUpTo      int    `json:"claude_up_to,omitempty"`

	// Permission memory: keys are approved "classes" like "bash:go test".
	AllowSession map[string]bool      `json:"-"`
	Audit        []PermissionDecision `json:"audit,omitempty"`
}

func New(root string) *Session {
	now := time.Now()
	return &Session{
		ID:           newID(),
		Root:         root,
		CreatedAt:    now,
		LastActive:   now,
		Messages:     []Message{},
		AllowSession: map[string]bool{},
	}
}

// Touch bumps the activity time (called whenever the transcript changes).
func (s *Session) Touch() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.LastActive = time.Now()
}

// SetTitle sets the display title. Empty titles are ignored.
func (s *Session) SetTitle(t string) {
	t = strings.TrimSpace(t)
	if t == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Title = t
}

// AutoTitle derives a title from the first user message when none was set.
func (s *Session) AutoTitle(first string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Title != "" {
		return
	}
	s.Title = DeriveTitle(first)
}

// CurrentTitle returns the title under the lock; safe while a turn is running.
func (s *Session) CurrentTitle() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Title
}

// DeriveTitle turns a message into a short, single-line title.
func DeriveTitle(text string) string {
	text = strings.TrimSpace(text)
	text = strings.Join(strings.Fields(text), " ")
	if text == "" {
		return ""
	}
	const max = 60
	if len(text) > max {
		text = strings.TrimSpace(text[:max]) + "…"
	}
	return text
}

func (s *Session) Append(m Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Messages = append(s.Messages, m)
}

func (s *Session) Snapshot() []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Message, len(s.Messages))
	copy(out, s.Messages)
	return out
}

// LastAssistant returns the concatenated content of the final assistant
// message, or "" when the session has none. Subagents use it to hand their
// conclusion back to the orchestrator without re-reading the whole transcript.
func (s *Session) LastAssistant() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.Messages) - 1; i >= 0; i-- {
		if s.Messages[i].Role == RoleAssistant && s.Messages[i].Content != "" {
			return s.Messages[i].Content
		}
	}
	return ""
}

func (s *Session) Audit_log(d PermissionDecision) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Audit = append(s.Audit, d)
}

// AuditSnapshot returns a copy of the permission audit trail.
func (s *Session) AuditSnapshot() []PermissionDecision {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]PermissionDecision, len(s.Audit))
	copy(out, s.Audit)
	return out
}

// SetTodos replaces the task list with a validated copy of items. Empty
// content is dropped, unknown statuses default to pending, at most one item is
// left in progress (the first one wins), and the list is capped at maxTodos.
func (s *Session) SetTodos(items []Todo) {
	clean := make([]Todo, 0, len(items))
	seenInProgress := false
	for _, t := range items {
		content := strings.TrimSpace(t.Content)
		if content == "" {
			continue
		}
		status := t.Status
		switch status {
		case TodoPending, TodoInProgress, TodoCompleted:
		default:
			status = TodoPending
		}
		if status == TodoInProgress {
			if seenInProgress {
				status = TodoPending
			} else {
				seenInProgress = true
			}
		}
		clean = append(clean, Todo{Content: content, Status: status, ActiveForm: strings.TrimSpace(t.ActiveForm)})
		if len(clean) >= maxTodos {
			break
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Todos = clean
}

// Claude returns the Claude Code conversation id and how many messages it has seen.
func (s *Session) Claude() (string, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ClaudeSessionID, s.ClaudeUpTo
}

// SetClaude records the Claude Code conversation id after a turn. It has seen
// every message in the transcript at that point.
func (s *Session) SetClaude(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ClaudeSessionID = id
	s.ClaudeUpTo = len(s.Messages)
}

// TodosSnapshot returns a copy of the current task list.
func (s *Session) TodosSnapshot() []Todo {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Todo, len(s.Todos))
	copy(out, s.Todos)
	return out
}

// MemoryKey returns a coarse key used for "allow for session" grants.
func MemoryKey(tool, args string) string {
	return tool + ":" + args
}

func (s *Session) Allowed(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.AllowSession[key]
}

func (s *Session) Allow(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.AllowSession[key] = true
}

// Capability grants are broader than exact-key approvals: they apply to a class
// of calls for the rest of the session (e.g. "read_outside").
func (s *Session) AllowedCapability(cap string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.AllowSession["cap:"+cap]
}

func (s *Session) AllowCapability(cap string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.AllowSession["cap:"+cap] = true
}

func (s *Session) Save(dir string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, s.ID+".json"), data, 0o600)
}

// Meta is a lightweight summary of a stored session, for listing.
type Meta struct {
	ID         string    `json:"id"`
	Root       string    `json:"root"`
	Title      string    `json:"title,omitempty"`
	ProjectID  string    `json:"project_id,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	LastActive time.Time `json:"last_active"`
	Archived   bool      `json:"archived,omitempty"`
	Messages   int       `json:"messages"`
}

// Load reads a stored session by id. Permission memory is intentionally not
// restored across app restarts; only the transcript is.
func Load(dir, id string) (*Session, error) {
	data, err := os.ReadFile(filepath.Join(dir, id+".json"))
	if err != nil {
		return nil, err
	}
	var s Session
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, err
	}
	if s.AllowSession == nil {
		s.AllowSession = map[string]bool{}
	}
	if s.Messages == nil {
		s.Messages = []Message{}
	}
	if s.LastActive.IsZero() {
		s.LastActive = s.CreatedAt
	}
	return &s, nil
}

// List returns stored sessions, newest-activity first. Corrupt files are
// skipped.
func List(dir string) []Meta {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []Meta{}
	}
	out := []Meta{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var s Session
		if err := json.Unmarshal(data, &s); err != nil || s.ID == "" {
			continue
		}
		last := s.LastActive
		if last.IsZero() {
			last = s.CreatedAt
		}
		out = append(out, Meta{
			ID:         s.ID,
			Root:       s.Root,
			Title:      s.Title,
			ProjectID:  s.ProjectID,
			CreatedAt:  s.CreatedAt,
			LastActive: last,
			Archived:   s.Archived,
			Messages:   len(s.Messages),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastActive.After(out[j].LastActive) })
	return out
}

// Delete permanently removes a stored session file.
func Delete(dir, id string) error {
	return os.Remove(filepath.Join(dir, id+".json"))
}

// Archive marks a session archived (recoverable) or restores it.
func Archive(dir, id string, archived bool) error {
	s, err := Load(dir, id)
	if err != nil {
		return err
	}
	s.Archived = archived
	s.Touch()
	return s.Save(dir)
}

// ArchiveStale archives every active session whose last activity is older than
// the given age. It is idempotent: already-archived sessions are skipped, so
// after the first sweep it does no writes. Returns how many were archived.
func ArchiveStale(dir string, age time.Duration) int {
	cutoff := time.Now().Add(-age)
	n := 0
	for _, m := range List(dir) {
		if m.Archived || m.LastActive.After(cutoff) {
			continue
		}
		if err := Archive(dir, m.ID, true); err == nil {
			n++
		}
	}
	return n
}
