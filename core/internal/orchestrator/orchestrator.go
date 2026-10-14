// Package orchestrator tracks the subagents an orchestrator session has
// spawned, along with the lifecycle state the UI groups them by.
//
// The command bridge UI shows three sections — current, paused, and done —
// so this package owns exactly those states and the transitions between
// them. It is deliberately transport-agnostic: the server layer wraps a
// Manager per session and broadcasts the snapshots it produces.
package orchestrator

import (
	"crypto/rand"
	"encoding/hex"
	"sort"
	"sync"
	"time"
)

// State is the lifecycle position of a single subagent. The UI derives its
// three sections directly from these values:
//
//	current → StateRunning, StateWaiting, StateQueued
//	paused  → StatePaused
//	done    → StateDone, StateFailed
type State string

const (
	// StateQueued means the subagent exists but has not started working.
	StateQueued State = "queued"
	// StateRunning means it is actively working.
	StateRunning State = "running"
	// StateWaiting means it is alive but blocked on something (a dependency,
	// or the orchestrator's attention).
	StateWaiting State = "waiting"
	// StatePaused means a human paused it. It can be resumed.
	StatePaused State = "paused"
	// StateDone means it completed successfully.
	StateDone State = "done"
	// StateFailed means it terminated with an error.
	StateFailed State = "failed"
)

// Section is the coarse bucket the UI renders. The three values map 1:1 to
// the command bridge's Current / Paused / Done columns.
type Section string

const (
	SectionCurrent Section = "current"
	SectionPaused  Section = "paused"
	SectionDone    Section = "done"
)

// Section returns the UI bucket a state belongs to.
func (s State) Section() Section {
	switch s {
	case StatePaused:
		return SectionPaused
	case StateDone, StateFailed:
		return SectionDone
	default:
		return SectionCurrent
	}
}

// Active reports whether the subagent is still occupying orchestrator
// attention (i.e. not in the done section).
func (s State) Active() bool { return s.Section() != SectionDone }

// CanPause reports whether a transition to paused is legal.
func (s State) CanPause() bool {
	return s == StateRunning || s == StateWaiting || s == StateQueued
}

// CanResume reports whether a paused subagent can be returned to work.
func (s State) CanResume() bool { return s == StatePaused }

// Subagent is one delegated worker owned by an orchestrator session.
type Subagent struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Role      string    `json:"role,omitempty"`
	Task      string    `json:"task,omitempty"`
	State     State     `json:"state"`
	Done      int       `json:"done"`
	Total     int       `json:"total"`
	Tokens    int       `json:"tokens,omitempty"`
	DependsOn string    `json:"depends_on,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// StateBeforePause remembers where a paused subagent should return to, so
	// resuming a queued worker does not silently promote it to running.
	StateBeforePause State `json:"-"`
	// Transcript holds the subagent's own messages so the operator view can
	// show what it actually did. It is not serialised in list responses (it is
	// large); the operator endpoint fetches it on demand.
	Transcript []Message `json:"-"`
	// Result is the subagent's final text, surfaced in the operator view.
	Result string `json:"result,omitempty"`
	// Dismissed hides the subagent from the inbox without removing it from
	// the board. Any later state change clears it, so new attention (a
	// pause, a failure, a finish) resurfaces in the inbox.
	Dismissed bool `json:"dismissed,omitempty"`
}

// Message is one entry in a subagent's transcript, kept deliberately close to
// the session message shape so the UI can render it with the same code.
type Message struct {
	Role string `json:"role"`           // user | assistant | tool
	Text string `json:"text,omitempty"` // content
	Tool string `json:"tool,omitempty"` // tool name, for role=="tool"
	Args string `json:"args,omitempty"` // tool args, for role=="tool"
}

// Section exposes the subagent's UI bucket.
func (s Subagent) Section() Section { return s.State.Section() }

// Progress is the completion fraction in [0,1] used to size progress bars.
func (s Subagent) Progress() float64 {
	if s.Total <= 0 {
		return 0
	}
	p := float64(s.Done) / float64(s.Total)
	if p < 0 {
		return 0
	}
	if p > 1 {
		return 1
	}
	return p
}

func newID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return time.Now().Format("150405.000000")
	}
	return hex.EncodeToString(b[:])
}

// Snapshot is an immutable view of every subagent, grouped by section. The
// server serialises this straight to the UI, so it carries both the flat list
// and the pre-grouped buckets the command bridge binds to.
type Snapshot struct {
	Current []Subagent `json:"current"`
	Paused  []Subagent `json:"paused"`
	Done    []Subagent `json:"done"`
	All     []Subagent `json:"all"`
}

// Manager owns the subagents for one orchestrator session. All methods are
// safe for concurrent use.
type Manager struct {
	mu        sync.RWMutex
	byID      map[string]*Subagent
	order     []string // insertion order, so the UI does not reshuffle on update
	sessionID string
}

// NewManager returns an empty manager bound to an orchestrator session id.
func NewManager(sessionID string) *Manager {
	return &Manager{byID: map[string]*Subagent{}, sessionID: sessionID}
}

// SessionID reports the orchestrator session this manager belongs to.
func (m *Manager) SessionID() string { return m.sessionID }

// Spawn registers a new subagent and returns its id. An empty state starts it
// as queued, which is the natural state for a freshly delegated task.
func (m *Manager) Spawn(name, role, task string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	s := &Subagent{
		ID:        newID(),
		Name:      name,
		Role:      role,
		Task:      task,
		State:     StateQueued,
		CreatedAt: now,
		UpdatedAt: now,
	}
	m.byID[s.ID] = s
	m.order = append(m.order, s.ID)
	return s.ID
}

// SetState moves a subagent to a new state, remembering the pre-pause state so
// a resume is lossless. It reports whether the id was found.
func (m *Manager) SetState(id string, st State) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.byID[id]
	if !ok {
		return false
	}
	if st == StatePaused && s.State.CanPause() {
		s.StateBeforePause = s.State
	}
	if s.State == st {
		return true
	}
	s.State = st
	s.Dismissed = false
	s.UpdatedAt = time.Now()
	return true
}

// Finish records a terminal state for a subagent whose work has ended, but only
// if it is still active (current or paused). If someone already moved it to
// done/failed by hand — e.g. "Mark done" in the UI — that decision stands. It
// reports whether the state was changed.
func (m *Manager) Finish(id string, st State) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.byID[id]
	if !ok || !s.State.Active() {
		return false
	}
	s.State = st
	s.StateBeforePause = ""
	s.Dismissed = false
	s.UpdatedAt = time.Now()
	return true
}

// Pause pauses a subagent. It is a no-op returning false for ids that are
// unknown or already finished, so callers do not need to pre-check.
func (m *Manager) Pause(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.byID[id]
	if !ok || !s.State.CanPause() {
		return false
	}
	s.StateBeforePause = s.State
	s.State = StatePaused
	s.Dismissed = false
	s.UpdatedAt = time.Now()
	return true
}

// Resume returns a paused subagent to the state it held before pausing,
// defaulting to running when that is unknown.
func (m *Manager) Resume(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.byID[id]
	if !ok || !s.State.CanResume() {
		return false
	}
	back := s.StateBeforePause
	if back == "" || back == StatePaused {
		back = StateRunning
	}
	s.State = back
	s.StateBeforePause = ""
	s.Dismissed = false
	s.UpdatedAt = time.Now()
	return true
}

// Dismiss hides one subagent from the inbox, leaving it on the board. It
// reports whether the id was found.
func (m *Manager) Dismiss(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.byID[id]
	if !ok {
		return false
	}
	s.Dismissed = true
	return true
}

// InInbox reports whether a state wants the user's attention: waiting,
// paused, done or failed. Queued and running workers are not inbox items.
func (s State) InInbox() bool {
	return s != StateQueued && s != StateRunning
}

// DismissAll clears the inbox: it hides every subagent currently in it and
// returns how many it dismissed.
func (m *Manager) DismissAll() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, s := range m.byID {
		if s.State.InInbox() && !s.Dismissed {
			s.Dismissed = true
			n++
		}
	}
	return n
}

// Progress records how far a subagent has got. total <= 0 clears the bar.
func (m *Manager) Progress(id string, done, total int) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.byID[id]
	if !ok {
		return false
	}
	s.Done, s.Total = done, total
	s.UpdatedAt = time.Now()
	return true
}

// AddTokens accumulates token usage for a subagent.
func (m *Manager) AddTokens(id string, n int) bool {
	if n <= 0 {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.byID[id]
	if !ok {
		return false
	}
	s.Tokens += n
	s.UpdatedAt = time.Now()
	return true
}

// Append adds one entry to a subagent's transcript. It is a no-op for unknown
// ids so callers do not need to check first.
func (m *Manager) Append(id string, msg Message) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.byID[id]
	if !ok {
		return false
	}
	s.Transcript = append(s.Transcript, msg)
	s.UpdatedAt = time.Now()
	return true
}

// SetResult records a subagent's final text.
func (m *Manager) SetResult(id, text string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.byID[id]
	if !ok {
		return false
	}
	s.Result = text
	s.UpdatedAt = time.Now()
	return true
}

// Transcript returns a copy of one subagent's transcript plus its result.
func (m *Manager) Transcript(id string) ([]Message, string, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.byID[id]
	if !ok {
		return nil, "", false
	}
	out := make([]Message, len(s.Transcript))
	copy(out, s.Transcript)
	return out, s.Result, true
}

// Remove deletes a subagent entirely.
func (m *Manager) Remove(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.byID[id]; !ok {
		return false
	}
	delete(m.byID, id)
	for i, oid := range m.order {
		if oid == id {
			m.order = append(m.order[:i], m.order[i+1:]...)
			break
		}
	}
	return true
}

// Get returns a copy of one subagent.
func (m *Manager) Get(id string) (Subagent, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.byID[id]
	if !ok {
		return Subagent{}, false
	}
	return *s, true
}

// Snapshot groups every subagent into the three UI sections. Ordering follows
// insertion order within each section so the board does not jump around as
// states change.
func (m *Manager) Snapshot() Snapshot {
	m.mu.RLock()
	defer m.mu.RUnlock()
	// Initialise the slices so an empty section serialises as [] rather than
	// null — the UI iterates them directly and would otherwise need a guard.
	snap := Snapshot{
		Current: []Subagent{},
		Paused:  []Subagent{},
		Done:    []Subagent{},
		All:     []Subagent{},
	}
	for _, id := range m.order {
		s := *m.byID[id]
		snap.All = append(snap.All, s)
		switch s.Section() {
		case SectionPaused:
			snap.Paused = append(snap.Paused, s)
		case SectionDone:
			snap.Done = append(snap.Done, s)
		default:
			snap.Current = append(snap.Current, s)
		}
	}
	return snap
}

// Counts returns how many subagents sit in each section. Useful for the
// section headers' little counters.
func (m *Manager) Counts() (current, paused, done int) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, s := range m.byID {
		switch s.Section() {
		case SectionPaused:
			paused++
		case SectionDone:
			done++
		default:
			current++
		}
	}
	return
}

// SortByName orders a snapshot's sections alphabetically. Handy for tests and
// for callers that want deterministic output.
func (s Snapshot) SortByName() {
	less := func(list []Subagent) {
		sort.SliceStable(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	}
	less(s.Current)
	less(s.Paused)
	less(s.Done)
	less(s.All)
}
