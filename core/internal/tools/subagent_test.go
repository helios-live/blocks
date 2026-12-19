package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/helios-live/blocks/core/internal/orchestrator"
)

// fakeStore is a minimal SubagentStore backed by a real manager, so the tool is
// exercised against the same grouping the UI consumes.
type fakeStore struct{ m *orchestrator.Manager }

func newFakeStore() *fakeStore { return &fakeStore{m: orchestrator.NewManager("s")} }

func (f *fakeStore) Spawn(n, r, t string) string                   { return f.m.Spawn(n, r, t) }
func (f *fakeStore) SetState(id string, s orchestrator.State) bool { return f.m.SetState(id, s) }
func (f *fakeStore) Pause(id string) bool                          { return f.m.Pause(id) }
func (f *fakeStore) Resume(id string) bool                         { return f.m.Resume(id) }
func (f *fakeStore) Progress(id string, d, t int) bool             { return f.m.Progress(id, d, t) }
func (f *fakeStore) AddTokens(id string, n int) bool               { return f.m.AddTokens(id, n) }
func (f *fakeStore) Remove(id string) bool                         { return f.m.Remove(id) }
func (f *fakeStore) Get(id string) (orchestrator.Subagent, bool)   { return f.m.Get(id) }
func (f *fakeStore) Snapshot() orchestrator.Snapshot               { return f.m.Snapshot() }

func runToolHelper(t *testing.T, tool *SubagentTool, args map[string]any) Result {
	t.Helper()
	raw, _ := json.Marshal(args)
	return tool.Run(context.Background(), "", raw)
}

func TestSubagentToolSpawn(t *testing.T) {
	st := newFakeStore()
	tool := &SubagentTool{Store: st}

	res := runToolHelper(t, tool, map[string]any{"action": "spawn", "name": "forge", "role": "Builder", "task": "build it", "state": "running"})
	if res.Error {
		t.Fatalf("spawn errored: %s", res.Output)
	}
	if !strings.Contains(res.Output, "spawned forge") {
		t.Fatalf("spawn output = %q", res.Output)
	}
	snap := st.Snapshot()
	if len(snap.Current) != 1 || snap.Current[0].Name != "forge" {
		t.Fatalf("board after spawn = %+v", snap)
	}
	if snap.Current[0].State != orchestrator.StateRunning {
		t.Fatalf("spawn state = %q, want running", snap.Current[0].State)
	}
}

func TestSubagentToolSpawnRequiresName(t *testing.T) {
	tool := &SubagentTool{Store: newFakeStore()}
	res := runToolHelper(t, tool, map[string]any{"action": "spawn"})
	if !res.Error {
		t.Fatal("spawn without name should error")
	}
}

func TestSubagentToolLifecycle(t *testing.T) {
	st := newFakeStore()
	tool := &SubagentTool{Store: st}
	runToolHelper(t, tool, map[string]any{"action": "spawn", "name": "forge", "state": "running"})
	id := st.Snapshot().Current[0].ID

	if r := runToolHelper(t, tool, map[string]any{"action": "progress", "id": id, "done": 2, "total": 5}); r.Error {
		t.Fatalf("progress: %s", r.Output)
	}
	if got := st.Snapshot().Current[0].Progress(); got != 0.4 {
		t.Fatalf("progress = %v, want 0.4", got)
	}

	if r := runToolHelper(t, tool, map[string]any{"action": "tokens", "id": id, "tokens": 120}); r.Error {
		t.Fatalf("tokens: %s", r.Output)
	}
	if got := st.Snapshot().Current[0].Tokens; got != 120 {
		t.Fatalf("tokens = %d, want 120", got)
	}

	// pause moves it out of current into paused
	if r := runToolHelper(t, tool, map[string]any{"action": "pause", "id": id}); r.Error {
		t.Fatalf("pause: %s", r.Output)
	}
	snap := st.Snapshot()
	if len(snap.Paused) != 1 || len(snap.Current) != 0 {
		t.Fatalf("after pause: current=%d paused=%d", len(snap.Current), len(snap.Paused))
	}

	// resume returns it to running (its pre-pause state)
	if r := runToolHelper(t, tool, map[string]any{"action": "resume", "id": id}); r.Error {
		t.Fatalf("resume: %s", r.Output)
	}
	snap = st.Snapshot()
	if len(snap.Current) != 1 || snap.Current[0].State != orchestrator.StateRunning {
		t.Fatalf("after resume: %+v", snap.Current)
	}

	// done moves it to the done section
	if r := runToolHelper(t, tool, map[string]any{"action": "state", "id": id, "state": "done"}); r.Error {
		t.Fatalf("state done: %s", r.Output)
	}
	if got := st.Snapshot(); len(got.Done) != 1 {
		t.Fatalf("after done: done=%d", len(got.Done))
	}

	// remove clears it
	if r := runToolHelper(t, tool, map[string]any{"action": "remove", "id": id}); r.Error {
		t.Fatalf("remove: %s", r.Output)
	}
	if got := st.Snapshot(); len(got.All) != 0 {
		t.Fatalf("after remove: all=%d", len(got.All))
	}
}

func TestSubagentToolRejectsBadInput(t *testing.T) {
	tool := &SubagentTool{Store: newFakeStore()}
	cases := []map[string]any{
		{"action": "state", "id": "nope", "state": "running"}, // unknown id
		{"action": "state", "id": "nope", "state": "banana"},  // bad state
		{"action": "pause", "id": "nope"},                     // unknown id
		{"action": "resume", "id": "nope"},                    // unknown id
		{"action": "tokens", "id": "nope", "tokens": 5},       // unknown id
		{"action": "tokens", "id": "nope", "tokens": -3},      // non-positive
		{"action": ""},        // missing action
		{"action": "explode"}, // unknown action
	}
	for _, c := range cases {
		if res := runToolHelper(t, tool, c); !res.Error {
			t.Errorf("args %v should have errored, got %q", c, res.Output)
		}
	}
}

func TestSubagentToolList(t *testing.T) {
	st := newFakeStore()
	tool := &SubagentTool{Store: st}
	runToolHelper(t, tool, map[string]any{"action": "spawn", "name": "scout", "state": "done"})
	runToolHelper(t, tool, map[string]any{"action": "spawn", "name": "forge", "state": "running"})
	runToolHelper(t, tool, map[string]any{"action": "spawn", "name": "scribe", "state": "paused"})

	res := runToolHelper(t, tool, map[string]any{"action": "list"})
	if res.Error {
		t.Fatalf("list errored: %s", res.Output)
	}
	for _, want := range []string{"current:", "paused:", "done:", "forge", "scribe", "scout"} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("list output missing %q: %s", want, res.Output)
		}
	}
}

func TestSubagentToolEmptyList(t *testing.T) {
	tool := &SubagentTool{Store: newFakeStore()}
	res := runToolHelper(t, tool, map[string]any{"action": "list"})
	if res.Error || res.Output != "no subagents" {
		t.Fatalf("empty list = %q (err=%v)", res.Output, res.Error)
	}
}

func TestSubagentToolNoStore(t *testing.T) {
	tool := &SubagentTool{}
	if res := runToolHelper(t, tool, map[string]any{"action": "list"}); !res.Error {
		t.Fatal("tool without store should error")
	}
}

// The tool's schema must be valid JSON, since it is embedded in every request.
func TestSubagentToolSchemaValidJSON(t *testing.T) {
	var v any
	if err := json.Unmarshal((&SubagentTool{}).Schema(), &v); err != nil {
		t.Fatalf("schema is not valid JSON: %v", err)
	}
}

/* ---------- runner: does spawning actually DO work? ---------- */

// fakeRunner records what it was asked to run and returns a canned result.
type fakeRunner struct {
	got       []string
	out       string
	err       error
	callCount int
}

func (f *fakeRunner) RunSubagent(ctx context.Context, id, name, task string) (string, error) {
	f.callCount++
	f.got = append(f.got, name+": "+task)
	return f.out, f.err
}

// spawnedID pulls the subagent id out of a runner-mode spawn result
// ("spawned name (role) id=<id>; it is running in the background...").
func spawnedID(t *testing.T, out string) string {
	t.Helper()
	i := strings.Index(out, "id=")
	if i < 0 {
		t.Fatalf("spawn output has no id: %q", out)
	}
	rest := out[i+len("id="):]
	if end := strings.IndexAny(rest, "; \n"); end >= 0 {
		rest = rest[:end]
	}
	return rest
}

// A spawn with a runner must: return at once with the id while the work runs
// in the background, actually invoke the runner with the task, and — via the
// wait action — return the result and land the subagent in done.
func TestSpawnWithRunnerExecutesWork(t *testing.T) {
	st := newFakeStore()
	rnr := &fakeRunner{out: "found 3 call sites"}
	tool := &SubagentTool{Store: st, Runner: rnr, MaxDepth: 1}

	res := runToolHelper(t, tool, map[string]any{
		"action": "spawn", "name": "scout", "role": "Explorer",
		"task": "find the render path",
	})
	if res.Error {
		t.Fatalf("spawn errored: %s", res.Output)
	}
	if !strings.Contains(res.Output, "spawned scout") || !strings.Contains(res.Output, "wait") {
		t.Fatalf("spawn output = %q, want an immediate spawned/wait hint", res.Output)
	}
	id := spawnedID(t, res.Output)

	res = runToolHelper(t, tool, map[string]any{"action": "wait", "id": id, "seconds": 10})
	if res.Error {
		t.Fatalf("wait errored: %s", res.Output)
	}
	// wait observed job.done closing, so the runner's writes are visible here.
	if rnr.callCount != 1 {
		t.Fatalf("runner called %d times, want 1", rnr.callCount)
	}
	if len(rnr.got) != 1 || rnr.got[0] != "scout: find the render path" {
		t.Fatalf("runner got %v", rnr.got)
	}
	// The result must come back to the orchestrator in the tool output.
	if !strings.Contains(res.Output, "scout finished") || !strings.Contains(res.Output, "found 3 call sites") {
		t.Fatalf("wait output missing runner result: %q", res.Output)
	}
	// And the board must show it finished.
	snap := st.Snapshot()
	if len(snap.Done) != 1 || snap.Done[0].Name != "scout" {
		t.Fatalf("subagent not in done: %+v", snap)
	}
	if snap.Done[0].State != orchestrator.StateDone {
		t.Fatalf("state = %q, want done", snap.Done[0].State)
	}
}

// A runner that fails must land the subagent in failed and surface the error
// as a tool error, so the orchestrator can recover rather than hang.
func TestSpawnWithFailingRunnerMarksFailed(t *testing.T) {
	st := newFakeStore()
	rnr := &fakeRunner{out: "partial", err: context.DeadlineExceeded}
	tool := &SubagentTool{Store: st, Runner: rnr, MaxDepth: 1}

	res := runToolHelper(t, tool, map[string]any{
		"action": "spawn", "name": "forge", "task": "build it",
	})
	// Spawn itself succeeds: the failure happens in the background.
	if res.Error {
		t.Fatalf("spawn errored: %s", res.Output)
	}
	id := spawnedID(t, res.Output)

	res = runToolHelper(t, tool, map[string]any{"action": "wait", "id": id, "seconds": 10})
	if !res.Error {
		t.Fatalf("waiting on a failing subagent should return a tool error, got %q", res.Output)
	}
	if !strings.Contains(res.Output, "forge failed") {
		t.Fatalf("output = %q", res.Output)
	}
	snap := st.Snapshot()
	if len(snap.Done) != 1 || snap.Done[0].State != orchestrator.StateFailed {
		t.Fatalf("want one failed subagent, got %+v", snap)
	}
}

// Depth guard: a worker at the limit must be refused, not recursed into.
func TestSpawnRespectsDepthLimit(t *testing.T) {
	st := newFakeStore()
	rnr := &fakeRunner{out: "should not run"}
	tool := &SubagentTool{Store: st, Runner: rnr, Depth: 1, MaxDepth: 1}

	res := runToolHelper(t, tool, map[string]any{
		"action": "spawn", "name": "nested", "task": "spawn more",
	})
	if !res.Error {
		t.Fatal("spawn beyond depth limit should error")
	}
	if !strings.Contains(res.Output, "depth limit") {
		t.Fatalf("output = %q", res.Output)
	}
	if rnr.callCount != 0 {
		t.Fatalf("runner must not run past the depth limit (called %d)", rnr.callCount)
	}
	if len(st.Snapshot().All) != 0 {
		t.Fatal("no subagent should be created past the depth limit")
	}
}

// Spawning without a task is meaningless — it must be rejected, or the runner
// would be asked to do nothing.
func TestSpawnRequiresTaskWithRunner(t *testing.T) {
	tool := &SubagentTool{Store: newFakeStore(), Runner: &fakeRunner{}, MaxDepth: 1}
	if res := runToolHelper(t, tool, map[string]any{"action": "spawn", "name": "x"}); !res.Error {
		t.Fatal("spawn without a task should error when a runner is set")
	}
}

// State-only mode must keep working exactly as before (no runner).
func TestSpawnWithoutRunnerIsStateOnly(t *testing.T) {
	st := newFakeStore()
	tool := &SubagentTool{Store: st}
	res := runToolHelper(t, tool, map[string]any{
		"action": "spawn", "name": "scribe", "state": "running",
	})
	if res.Error {
		t.Fatalf("state-only spawn errored: %s", res.Output)
	}
	snap := st.Snapshot()
	if len(snap.Current) != 1 || snap.Current[0].State != orchestrator.StateRunning {
		t.Fatalf("state-only spawn wrong: %+v", snap.Current)
	}
}

// Progress/tokens/pause from inside a running worker must still work while a
// runner is configured.
func TestLifecycleStillWorksWithRunner(t *testing.T) {
	st := newFakeStore()
	tool := &SubagentTool{Store: st, Runner: &fakeRunner{out: "ok"}, MaxDepth: 1}
	res := runToolHelper(t, tool, map[string]any{"action": "spawn", "name": "w", "task": "t"})
	if res.Error {
		t.Fatalf("spawn errored: %s", res.Output)
	}
	id := spawnedID(t, res.Output)
	if r := runToolHelper(t, tool, map[string]any{"action": "wait", "id": id, "seconds": 10}); r.Error {
		t.Fatalf("wait: %s", r.Output)
	}

	if r := runToolHelper(t, tool, map[string]any{"action": "progress", "id": id, "done": 1, "total": 2}); r.Error {
		t.Fatalf("progress: %s", r.Output)
	}
	if r := runToolHelper(t, tool, map[string]any{"action": "tokens", "id": id, "tokens": 42}); r.Error {
		t.Fatalf("tokens: %s", r.Output)
	}
	s := st.Snapshot().Done[0]
	if s.Done != 1 || s.Total != 2 || s.Tokens != 42 {
		t.Fatalf("lifecycle edits lost: %+v", s)
	}
}
