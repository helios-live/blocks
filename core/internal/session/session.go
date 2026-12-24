package session

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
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
	// Reasoning is the model's thinking for this assistant message. Local
	// Qwen3 models (and Claude's extended thinking) stream it separately from
	// the answer; it is kept for display and deliberately not replayed to the
	// provider as the assistant's content.
	Reasoning string `json:"reasoning,omitempty"`
	// Pruned, when set, is the note the model is sent in place of this message.
	// The message itself stays here, for the UI, search and recall.
	Pruned string `json:"pruned,omitempty"`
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

// LLM is one session's model wiring (which provider, which models). It is
// captured from the server's settings when the session is created and updated
// whenever the user changes them in that session's Settings, so picking a model
// in one tab never disturbs another. Credentials (API key, Claude token) are
// deliberately not part of it: they are process-wide secrets, not a per-session
// choice.
type LLM struct {
	Provider         string `json:"provider,omitempty"`
	ChatModel        string `json:"chat_model,omitempty"`
	JudgeModel       string `json:"judge_model,omitempty"`
	Nitro            bool   `json:"nitro,omitempty"`
	ClaudeChatModel  string `json:"claude_chat_model,omitempty"`
	ClaudeJudgeModel string `json:"claude_judge_model,omitempty"`
	LocalBaseURL     string `json:"local_base_url,omitempty"`
	LocalChatModel   string `json:"local_chat_model,omitempty"`
	LocalJudgeModel  string `json:"local_judge_model,omitempty"`
	// LocalReason is a pointer so an explicitly cleared switch (reasoning left
	// on) is distinguishable from one that was never set.
	LocalReason *string `json:"local_reason,omitempty"`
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

	// Draft and Queued are the running turn's unfinished part and the messages
	// waiting for it. Settle folds them into Messages after an interruption.
	Draft  *Draft   `json:"draft,omitempty"`
	Queued []Prompt `json:"queued,omitempty"`

	// Todos is the agent's task list for this session, persisted so the plan
	// panel survives app restarts.
	Todos []Todo `json:"todos,omitempty"`

	// ClaudeSessionID is the Claude Code conversation this session resumes when
	// it runs on the Claude subscription. ClaudeUpTo is how many messages that
	// conversation has seen, so turns taken on another provider since can be
	// replayed to it.
	ClaudeSessionID string `json:"claude_session_id,omitempty"`
	ClaudeUpTo      int    `json:"claude_up_to,omitempty"`
	// ClaudeSystem fingerprints the system prompt that conversation last
	// received. Claude Code keeps a conversation's first system prompt on
	// --resume (it ignores a new --system-prompt and --append-system-prompt),
	// so a changed prompt has to be delivered inside the next user message.
	ClaudeSystem string `json:"claude_system,omitempty"`

	// LastRef numbers tool results and Marked holds the ones the model no
	// longer needs, both on loc only (see prune.go).
	LastRef int `json:"last_ref,omitempty"`
	// CacheAt is when Claude last used this conversation's prompt cache.
	CacheAt time.Time    `json:"cache_at,omitzero"`
	Marked  map[int]bool `json:"marked,omitempty"`

	// Mode is this session's permission mode (see governor.Mode). Empty means
	// the default mode. Each session carries its own, so switching modes in
	// one tab never changes what another tab's agent may do.
	Mode string `json:"mode,omitempty"`

	// LLM is this session's model wiring. Nil means the session never had one
	// pinned (a session created before this existed): the server then falls
	// back to its global settings. New sessions capture the current global
	// settings, so "the latest manually set model" is what a new tab starts
	// with.
	LLM *LLM `json:"llm,omitempty"`

	// Permission memory: keys are approved "classes" like "bash:go test".
	AllowSession map[string]bool      `json:"-"`
	Audit        []PermissionDecision `json:"audit,omitempty"`

	// Asks are the questions the agent put to the user (ask_user, or a loc
	// script's ask()) with the replies, so the transcript can show them.
	Asks []AskRecord `json:"asks,omitempty"`

	// Said is what the user typed in this chat and the sessions opened from it
	// (see said.go).
	Said []Said `json:"said,omitempty"`
}

// AskRecord is one question set and the user's reply. At is the number of
// transcript messages when it was answered, which places it on reload. The
// questions and answers are kept as the tools package's JSON.
type AskRecord struct {
	CallID    string          `json:"call_id,omitempty"`
	Tool      string          `json:"tool,omitempty"`
	At        int             `json:"at"`
	Questions json.RawMessage `json:"questions"`
	Answers   json.RawMessage `json:"answers,omitempty"`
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

// LastActiveAt returns the activity time under the lock.
func (s *Session) LastActiveAt() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.LastActive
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
	if m.Role == RoleAssistant {
		s.Draft = nil // the message replaces what was streamed of it
	}
}

func (s *Session) Snapshot() []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Message, len(s.Messages))
	copy(out, s.Messages)
	return out
}

// SnapshotForModel returns the transcript to send to a model, with each
// assistant message's Reasoning cleared and pruned messages replaced by their
// notes. Thinking is kept on the session for
// display and reload, but it is not replayed: it is stale context the model
// does not need, it bloats the prompt, and some endpoints would read a
// reasoning field back as prior thinking. Provider requests are built from this
// rather than Snapshot so the guarantee is made where the transcript is sent,
// not only by the wire struct's field list.
func (s *Session) SnapshotForModel() []Message {
	out := s.Snapshot()
	for i := range out {
		out[i].Reasoning = ""
	}
	applyPruned(out)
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

// AddAsk records an answered question set, placed after the current messages.
func (s *Session) AddAsk(r AskRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r.At = len(s.Messages)
	s.Asks = append(s.Asks, r)
}

// AsksSnapshot returns a copy of the answered questions.
func (s *Session) AsksSnapshot() []AskRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]AskRecord, len(s.Asks))
	copy(out, s.Asks)
	return out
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

// ClaudeSystemPrint returns the fingerprint of the system prompt the Claude
// Code conversation last received.
func (s *Session) ClaudeSystemPrint() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ClaudeSystem
}

// SetClaudeSystemPrint records the fingerprint after a turn delivered it.
func (s *Session) SetClaudeSystemPrint(p string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ClaudeSystem = p
}

// CurrentMode returns the session's permission mode under the lock.
func (s *Session) CurrentMode() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Mode
}

// SetMode sets the session's permission mode. Callers validate it.
func (s *Session) SetMode(m string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Mode = m
}

// CurrentLLM returns a copy of the session's LLM selection, or nil when the
// session never pinned one (callers then fall back to the global settings).
func (s *Session) CurrentLLM() *LLM {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.LLM == nil {
		return nil
	}
	cp := *s.LLM
	if s.LLM.LocalReason != nil {
		r := *s.LLM.LocalReason
		cp.LocalReason = &r
	}
	return &cp
}

// SetLLM pins this session's model wiring. Callers normalise the value.
func (s *Session) SetLLM(llm *LLM) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.LLM = llm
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

// Save writes the session file. It replaces the file atomically: saves happen
// throughout a turn, and dying during one must not truncate the transcript.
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
	f, err := os.CreateTemp(dir, s.ID+".*.tmp") // created 0600
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), filepath.Join(dir, s.ID+".json"))
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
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
