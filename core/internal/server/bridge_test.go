package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/helios-live/blocks/core/internal/orchestrator"
)

// TestSubagentToolDrivesBridge checks that a model turn calling the `subagent`
// tool populates the orchestrator board the UI renders. Since spawn now EXECUTES
// the delegated work, the worker ends in the done section once its own model
// turn finishes.
func TestSubagentToolDrivesBridge(t *testing.T) {
	step := 0
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		step++
		switch step {
		case 1:
			// The model delegates: spawn a subagent with real work.
			sse(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"subagent","arguments":"{\"action\":\"spawn\",\"name\":\"forge\",\"role\":\"Builder\",\"task\":\"build the renderer\"}"}}]}}]}`)
		case 2:
			// The subagent's own turn: it answers without tools.
			sse(w, `{"choices":[{"delta":{"content":"renderer built"}}]}`)
		default:
			sse(w, `{"choices":[{"delta":{"content":"delegated"}}]}`)
		}
		sse(w, "[DONE]")
	}))
	defer mock.Close()

	srv, base, token := startServerRef(t, mock.URL, t.TempDir())
	openSession(t, base, token, t.TempDir())
	sid := sessionID(t, srv)

	evs := listenEvents(t, base, token)
	defer evs.close()
	sendMessage(t, base, token, "refactor the plan bar and get it reviewed")
	evs.untilDone(t)

	srv.mu.Lock()
	st := srv.sessions[sid]
	srv.mu.Unlock()
	if st == nil {
		t.Fatal("session vanished")
	}
	snap := st.subs.Snapshot()
	if len(snap.All) == 0 {
		t.Fatal("model called the subagent tool but the board is empty")
	}
	var forge *orchestrator.Subagent
	for i := range snap.All {
		if snap.All[i].Name == "forge" {
			forge = &snap.All[i]
		}
	}
	if forge == nil {
		t.Fatalf("forge not on the board: %+v", snap.All)
	}
	// Work was actually executed, so it should have finished, not stayed running.
	if forge.State != orchestrator.StateDone {
		t.Fatalf("forge state = %q, want done (work should have run)", forge.State)
	}
	if len(snap.Done) != 1 {
		t.Fatalf("forge should be in done, got %d there", len(snap.Done))
	}
}

// TestSubagentToolEventReachesClient confirms the SSE stream carries the board
// so the UI repaints without polling.
func TestSubagentToolEventReachesClient(t *testing.T) {
	step := 0
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		step++
		if step == 1 {
			// A task is required now that spawn executes work.
			sse(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"subagent","arguments":"{\"action\":\"spawn\",\"name\":\"scout\",\"task\":\"look around\"}"}}]}}]}`)
		} else {
			sse(w, `{"choices":[{"delta":{"content":"ok"}}]}`)
		}
		sse(w, "[DONE]")
	}))
	defer mock.Close()

	base, token := startServer(t, mock.URL, t.TempDir())
	openSession(t, base, token, t.TempDir())

	evs := listenEvents(t, base, token)
	defer evs.close()
	sendMessage(t, base, token, "delegate this")

	// Collect raw event JSON until the turn ends, looking for a populated
	// "subagents" event so the UI repaints without polling.
	got := evs.untilDone(t)
	sawSubagents := false
	for _, line := range got {
		if !strings.Contains(line, `"type":"subagents"`) {
			continue
		}
		if strings.Contains(line, `"name":"scout"`) {
			sawSubagents = true
		}
	}
	if !sawSubagents {
		t.Fatalf("no populated 'subagents' SSE event reached the client; events=%v", got)
	}
}

// Guard the JSON contract the UI depends on: grouped section keys.
func TestSnapshotJSONKeys(t *testing.T) {
	m := orchestrator.NewManager("s")
	id := m.Spawn("a", "r", "t")
	m.SetState(id, orchestrator.StateDone)
	raw, err := json.Marshal(m.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"current", "paused", "done", "all"} {
		if _, ok := got[k]; !ok {
			t.Errorf("snapshot JSON missing key %q", k)
		}
	}
}

// TestSubagentActuallyRunsWork is the end-to-end proof that delegation does
// real work rather than only recording state: the orchestrator calls the
// subagent tool, and the subagent runs its OWN model turn that reads a file.
func TestSubagentActuallyRunsWork(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root+"/notes.txt", "the secret is 42\n")

	const task = "read notes.txt and report the number"
	var fileRead atomic.Bool // the worker's model got the file's contents
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		c := readConvo(r)
		if c.firstUser == task {
			// The SUBAGENT's own turn: read the file, then conclude.
			if c.tools == 0 {
				sse(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"s1","type":"function","function":{"name":"read","arguments":"{\"path\":\"notes.txt\"}"}}]}}]}`)
			} else {
				raw, _ := io.ReadAll(r.Body)
				fileRead.Store(strings.Contains(string(raw), "the secret is 42"))
				sse(w, `{"choices":[{"delta":{"content":"the number is 42"}}]}`)
			}
		} else {
			switch c.tools {
			case 0: // Orchestrator delegates to a worker.
				sse(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"o1","type":"function","function":{"name":"subagent","arguments":"{\"action\":\"spawn\",\"name\":\"scout\",\"role\":\"Explorer\",\"task\":\"`+task+`\"}"}}]}}]}`)
			case 1: // ...then waits for its result.
				sse(w, waitCall("o2", c.lastSpawnID))
			default: // ...and summarises what the worker found.
				sse(w, `{"choices":[{"delta":{"content":"scout found it: 42"}}]}`)
			}
		}
		sse(w, "[DONE]")
	}))
	defer mock.Close()

	srv, base, token := startServerRef(t, mock.URL, root)
	openSession(t, base, token, root)
	sid := sessionID(t, srv)

	evs := listenEvents(t, base, token)
	defer evs.close()
	sendMessage(t, base, token, "find out what the number is")
	got := evs.untilDone(t)

	// 1. The subagent must exist and be DONE (not stuck running).
	srv.mu.Lock()
	st := srv.sessions[sid]
	srv.mu.Unlock()
	snap := st.subs.Snapshot()
	if len(snap.Done) != 1 {
		t.Fatalf("want 1 finished subagent, got current=%d paused=%d done=%d all=%d",
			len(snap.Current), len(snap.Paused), len(snap.Done), len(snap.All))
	}
	if snap.Done[0].Name != "scout" {
		t.Fatalf("wrong subagent: %+v", snap.Done[0])
	}

	// 2. The subagent must have actually read the file (proving real work). A
	// background worker's own events are not sent to the chat.
	if !fileRead.Load() {
		t.Fatalf("subagent never read the file; events=%v", got)
	}

	// 3. Its finding must reach the orchestrator as the tool result.
	sawFinding := false
	for _, line := range got {
		if strings.Contains(line, `"type":"tool_result"`) && strings.Contains(line, "the number is 42") {
			sawFinding = true
		}
	}
	if !sawFinding {
		t.Fatalf("subagent's finding never came back to the orchestrator; events=%v", got)
	}
}

// A worker must not be able to spawn its own workers (depth guard), even if the
// model asks it to.
func TestSubagentCannotNestBeyondDepth(t *testing.T) {
	// The worker runs in the background, so replies go by whose turn it is, not
	// by the order requests arrive in.
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		c := readConvo(r)
		worker := c.firstUser == "do it"
		switch {
		case worker && c.tools == 0:
			// The worker tries to delegate further — this must be refused.
			sse(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"s1","type":"function","function":{"name":"subagent","arguments":"{\"action\":\"spawn\",\"name\":\"nested\",\"task\":\"do it again\"}"}}]}}]}`)
		case worker:
			sse(w, `{"choices":[{"delta":{"content":"did it myself"}}]}`)
		case c.tools == 0:
			sse(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"o1","type":"function","function":{"name":"subagent","arguments":"{\"action\":\"spawn\",\"name\":\"worker\",\"task\":\"do it\"}"}}]}}]}`)
		case c.tools == 1:
			sse(w, waitCall("o2", c.lastSpawnID))
		default:
			sse(w, `{"choices":[{"delta":{"content":"done"}}]}`)
		}
		sse(w, "[DONE]")
	}))
	defer mock.Close()

	srv, base, token := startServerRef(t, mock.URL, t.TempDir())
	openSession(t, base, token, t.TempDir())
	sid := sessionID(t, srv)

	evs := listenEvents(t, base, token)
	defer evs.close()
	sendMessage(t, base, token, "delegate this")
	evs.untilDone(t)

	srv.mu.Lock()
	st := srv.sessions[sid]
	srv.mu.Unlock()
	snap := st.subs.Snapshot()
	// Only the original worker should exist; no "nested" subagent.
	if len(snap.All) != 1 {
		t.Fatalf("expected exactly 1 subagent, got %d: %+v", len(snap.All), snap.All)
	}
	for _, s := range snap.All {
		if s.Name == "nested" {
			t.Fatal("depth guard failed: a worker spawned its own worker")
		}
	}
}
