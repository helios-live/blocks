package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/helios-live/blocks/core/internal/orchestrator"
)

// SubagentStore is the slice of the orchestrator Manager this tool needs. It is
// an interface so the tool can be tested without a live manager, and so the
// tools package does not depend on the manager's concrete type.
type SubagentStore interface {
	Spawn(name, role, task string) string
	SetState(id string, st orchestrator.State) bool
	Pause(id string) bool
	Resume(id string) bool
	Progress(id string, done, total int) bool
	AddTokens(id string, n int) bool
	Remove(id string) bool
	Get(id string) (orchestrator.Subagent, bool)
	Snapshot() orchestrator.Snapshot
}

// SubagentRunner executes the actual work for a delegated subagent. The server
// supplies one backed by a real nested agent loop; keeping it an interface
// means the tools package never imports the agent package, and the tool stays
// testable with a fake.
//
// Run blocks until the subagent finishes and returns its final text. A non-nil
// error means the subagent failed, which the tool maps onto a failed state.
type SubagentRunner interface {
	RunSubagent(ctx context.Context, id, name, task string) (string, error)
}

// defaultMaxSubagentDepth is used when MaxDepth is left unset: the orchestrator
// may spawn workers, but workers may not spawn further workers.
const defaultMaxSubagentDepth = 1

// SubagentTool lets the orchestrator model delegate work to named subagents and
// keep their lifecycle in sync. Each call is a small state machine edit, so the
// command-bridge UI can group subagents into current / paused / done live.
//
// When a Runner is configured, "spawn" also runs the delegated work: the
// subagent is marked running, the runner executes a nested agent loop, and the
// result is returned to the orchestrator as this tool's output. Without a
// Runner the tool only records state, which is what the unit tests exercise.
type SubagentTool struct {
	Store SubagentStore
	// Runner, when non-nil, performs the delegated work for a spawn. Nil means
	// state-only mode.
	Runner SubagentRunner
	// MaxDepth guards against a subagent spawning its own subagents forever.
	// The server sets it once; zero means "no subagents may spawn" (top level).
	MaxDepth int
	// Depth is this runner's nesting level: 0 for the orchestrator itself.
	Depth int
	// OnChange is called after a background worker changes state (finishes or
	// fails), so the UI can repaint without waiting for the next tool call.
	OnChange func()
	// WorkerTimeout bounds one background worker. Zero means the default.
	WorkerTimeout time.Duration

	mu   sync.Mutex
	jobs map[string]*subJob
}

// subJob is one background worker. done closes when it finishes.
type subJob struct {
	done   chan struct{}
	cancel context.CancelFunc
	out    string
	err    error
}

// Stop cancels a background worker started by this tool, if one is running.
func (t *SubagentTool) Stop(id string) {
	t.mu.Lock()
	job := t.jobs[id]
	t.mu.Unlock()
	if job != nil && job.cancel != nil {
		job.cancel()
	}
}

// StopAll cancels every background worker (the session is closing).
func (t *SubagentTool) StopAll() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, job := range t.jobs {
		if job.cancel != nil {
			job.cancel()
		}
	}
}

const (
	defaultWorkerTimeout = 15 * time.Minute
	defaultWaitSeconds   = 60
	maxWaitSeconds       = 240
)

// start launches the delegated work in the background. Spawn must not block:
// a worker turn can take minutes, and blocking the orchestrator's tool call
// that long stalls the whole turn (and trips client-side tool timeouts).
// Running in the background also lets several workers run in parallel.
func (t *SubagentTool) start(id, name, task string) {
	timeout := t.WorkerTimeout
	if timeout <= 0 {
		timeout = defaultWorkerTimeout
	}
	// Detached from the spawning call's context on purpose: the orchestrator's
	// tool call returns immediately, and the worker must outlive it. The
	// timeout keeps a stuck worker from running forever; Stop cancels early.
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	job := &subJob{done: make(chan struct{}), cancel: cancel}
	t.mu.Lock()
	if t.jobs == nil {
		t.jobs = map[string]*subJob{}
	}
	t.jobs[id] = job
	t.mu.Unlock()

	go func() {
		defer cancel()
		out, err := t.Runner.RunSubagent(ctx, id, name, task)
		if err != nil {
			t.Store.SetState(id, orchestrator.StateFailed)
		} else {
			t.Store.SetState(id, orchestrator.StateDone)
		}
		job.out, job.err = out, err
		close(job.done)
		if t.OnChange != nil {
			t.OnChange()
		}
	}()
}

// wait blocks until the worker finishes or the deadline passes.
func (t *SubagentTool) wait(ctx context.Context, id string, seconds int) Result {
	t.mu.Lock()
	job := t.jobs[id]
	t.mu.Unlock()
	if job == nil {
		s, ok := t.Store.Get(id)
		if !ok {
			return Result{Output: "no such subagent " + id, Error: true}
		}
		return Result{Output: fmt.Sprintf("%s is not a background worker (state %s)", s.Name, s.State)}
	}
	if seconds <= 0 {
		seconds = defaultWaitSeconds
	}
	if seconds > maxWaitSeconds {
		seconds = maxWaitSeconds
	}
	name := id
	if s, ok := t.Store.Get(id); ok {
		name = s.Name
	}
	select {
	case <-job.done:
		if job.err != nil {
			return Result{Output: fmt.Sprintf("%s failed: %v\n%s", name, job.err, job.out), Error: true}
		}
		return Result{Output: fmt.Sprintf("%s finished:\n%s", name, job.out)}
	case <-time.After(time.Duration(seconds) * time.Second):
		return Result{Output: fmt.Sprintf("%s is still running after %ds; call wait again or check list", name, seconds)}
	case <-ctx.Done():
		return Result{Output: "wait cancelled", Error: true}
	case <-InterjectFrom(ctx):
		return Result{Output: fmt.Sprintf("%s is still running; stopped waiting because the user sent a new message. Read it, then call wait again if still needed.", name)}
	}
}

func NewSubagentTool(store SubagentStore) *SubagentTool { return &SubagentTool{Store: store} }

func (*SubagentTool) Name() string { return "subagent" }

func (*SubagentTool) Description() string {
	return "Manage subagents for this session. Use 'spawn' to create a named worker for a piece of the task; it runs in the background, so spawn several in parallel, then use 'wait' with each id to collect results. Otherwise update it with 'state', 'progress', or 'tokens' as it works. Use 'pause'/'resume' when the user wants to hold or release one, and 'remove' to drop it. Action 'list' returns the current board grouped into current, paused, and done. Keep subagent names short and lowercase (e.g. scout, forge, warden)."
}

func (*SubagentTool) Schema() json.RawMessage {
	return mustSchema(`{
		"type":"object",
		"properties":{
			"action":{"type":"string","enum":["spawn","wait","state","progress","tokens","pause","resume","remove","list"],"description":"The lifecycle operation to perform. spawn starts the worker in the background and returns at once; wait blocks (up to 'seconds') for its result."},
			"seconds":{"type":"integer","description":"For wait: how long to block before returning 'still running' (default 60, max 240)."},
			"id":{"type":"string","description":"Target subagent id. Required for everything except spawn and list."},
			"name":{"type":"string","description":"Short lowercase name for a spawned subagent, e.g. forge."},
			"role":{"type":"string","description":"One-word role, e.g. Explorer, Builder, Verifier, Docs."},
			"task":{"type":"string","description":"What this subagent is responsible for, in one sentence."},
			"state":{"type":"string","enum":["queued","running","waiting","paused","done","failed"],"description":"New state for the subagent."},
			"done":{"type":"integer","description":"Completed steps, for progress."},
			"total":{"type":"integer","description":"Total steps, for progress."},
			"tokens":{"type":"integer","description":"Token count to add."}
		},
		"required":["action"]
	}`)
}

func (t *SubagentTool) Run(ctx context.Context, root string, args json.RawMessage) Result {
	var a struct {
		Action  string `json:"action"`
		ID      string `json:"id"`
		Name    string `json:"name"`
		Role    string `json:"role"`
		Task    string `json:"task"`
		State   string `json:"state"`
		Done    int    `json:"done"`
		Total   int    `json:"total"`
		Tokens  int    `json:"tokens"`
		Seconds int    `json:"seconds"`
	}
	if err := decode(args, &a); err != nil {
		return Result{Output: err.Error(), Error: true}
	}
	if t.Store == nil {
		return Result{Output: "no subagent store bound", Error: true}
	}
	if a.Action == "" {
		return Result{Output: "action is required", Error: true}
	}

	switch a.Action {
	case "spawn":
		if strings.TrimSpace(a.Name) == "" {
			return Result{Output: "name is required to spawn a subagent", Error: true}
		}
		// A task is only meaningful when the spawn will actually be executed.
		// In state-only mode the orchestrator is just recording intent, so an
		// empty task is allowed there.
		if t.Runner != nil && strings.TrimSpace(a.Task) == "" {
			return Result{Output: "task is required to spawn a subagent", Error: true}
		}
		// Guard on depth regardless of whether a runner is attached: a worker's
		// subagent tool has no runner (state-only), and without this check it
		// would happily record a nested child and defeat the limit.
		//
		// A zero MaxDepth means "unset", not "no spawning", so a bare
		// SubagentTool{} still works; the server sets it explicitly.
		maxDepth := t.MaxDepth
		if maxDepth <= 0 {
			maxDepth = defaultMaxSubagentDepth
		}
		if t.Depth >= maxDepth {
			return Result{
				Output: fmt.Sprintf("subagent depth limit reached (%d); do the work directly instead of delegating further", maxDepth),
				Error:  true,
			}
		}

		id := t.Store.Spawn(a.Name, a.Role, a.Task)

		// Without a runner this is a state-only edit: the orchestrator will do
		// the work itself and report progress back through this same tool.
		if t.Runner == nil {
			if a.State != "" {
				if !validState(a.State) {
					return Result{Output: "unknown state " + a.State, Error: true}
				}
				t.Store.SetState(id, orchestrator.State(a.State))
			}
			return Result{Output: fmt.Sprintf("spawned %s (%s) id=%s", a.Name, a.Role, id)}
		}

		// With a runner, spawn means "go do it": mark it running and start the
		// work in the background. The orchestrator collects the result with
		// action "wait", so several workers can run in parallel.
		t.Store.SetState(id, orchestrator.StateRunning)
		t.start(id, a.Name, a.Task)
		return Result{Output: fmt.Sprintf("spawned %s (%s) id=%s; it is running in the background. Use action \"wait\" with this id to collect its result.", a.Name, a.Role, id)}

	case "wait":
		if a.ID == "" {
			return Result{Output: "id is required for wait", Error: true}
		}
		return t.wait(ctx, a.ID, a.Seconds)

	case "list":
		return Result{Output: summarizeSubagents(t.Store.Snapshot())}

	case "pause":
		if !t.Store.Pause(a.ID) {
			return Result{Output: "cannot pause " + a.ID, Error: true}
		}
		return Result{Output: "paused " + a.ID}

	case "resume":
		if !t.Store.Resume(a.ID) {
			return Result{Output: "cannot resume " + a.ID, Error: true}
		}
		return Result{Output: "resumed " + a.ID}

	case "remove":
		t.Stop(a.ID)
		if !t.Store.Remove(a.ID) {
			return Result{Output: "no such subagent " + a.ID, Error: true}
		}
		return Result{Output: "removed " + a.ID}

	case "state":
		if !validState(a.State) {
			return Result{Output: "unknown state " + a.State, Error: true}
		}
		if !t.Store.SetState(a.ID, orchestrator.State(a.State)) {
			return Result{Output: "no such subagent " + a.ID, Error: true}
		}
		// Marking a background worker done/failed by hand stops its run.
		if st := orchestrator.State(a.State); st == orchestrator.StateDone || st == orchestrator.StateFailed {
			t.Stop(a.ID)
		}
		return Result{Output: fmt.Sprintf("%s → %s", a.ID, a.State)}

	case "progress":
		if !t.Store.Progress(a.ID, a.Done, a.Total) {
			return Result{Output: "no such subagent " + a.ID, Error: true}
		}
		return Result{Output: fmt.Sprintf("%s progress %d/%d", a.ID, a.Done, a.Total)}

	case "tokens":
		if a.Tokens <= 0 {
			return Result{Output: "tokens must be positive", Error: true}
		}
		if !t.Store.AddTokens(a.ID, a.Tokens) {
			return Result{Output: "no such subagent " + a.ID, Error: true}
		}
		return Result{Output: fmt.Sprintf("%s +%d tokens", a.ID, a.Tokens)}
	}
	return Result{Output: "unknown action " + a.Action, Error: true}
}

func validState(s string) bool {
	switch orchestrator.State(s) {
	case orchestrator.StateQueued, orchestrator.StateRunning, orchestrator.StateWaiting,
		orchestrator.StatePaused, orchestrator.StateDone, orchestrator.StateFailed:
		return true
	}
	return false
}

// summarizeSubagents renders the board compactly for the model's context.
func summarizeSubagents(s orchestrator.Snapshot) string {
	if len(s.All) == 0 {
		return "no subagents"
	}
	var b strings.Builder
	write := func(label string, list []orchestrator.Subagent) {
		if len(list) == 0 {
			return
		}
		fmt.Fprintf(&b, "%s: ", label)
		for i, s := range list {
			if i > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "%s[%s]", s.Name, s.ID)
			if s.Total > 0 {
				fmt.Fprintf(&b, " %d/%d", s.Done, s.Total)
			}
		}
		b.WriteString("\n")
	}
	write("current", s.Current)
	write("paused", s.Paused)
	write("done", s.Done)
	return strings.TrimRight(b.String(), "\n")
}
