package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/helios-live/blocks/core/internal/orchestrator"
)

// subsResponse is the shape of GET/POST /subagents. The grouped fields are
// promoted so tests can read them without digging through Subagents.
type subsResponse struct {
	OK        bool                    `json:"ok"`
	Subagents *orchestrator.Snapshot  `json:"subagents"`
	Current   []orchestrator.Subagent `json:"current"`
	Paused    []orchestrator.Subagent `json:"paused"`
	Done      []orchestrator.Subagent `json:"done"`
	All       []orchestrator.Subagent `json:"all"`
}

// subsAction drives one POST /subagents call and returns the decoded body.
func subsAction(t *testing.T, base, token string, payload map[string]any) subsResponse {
	t.Helper()
	body, _ := json.Marshal(payload)
	req, _ := http.NewRequest("POST", base+"/subagents", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("subagents POST status %d", resp.StatusCode)
	}
	var out subsResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func subsGet(t *testing.T, base, token, sessionID string) subsResponse {
	t.Helper()
	req, _ := http.NewRequest("GET", base+"/subagents?session_id="+sessionID, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out subsResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

// startServerRef is like startServer but also hands back the *Server so tests
// can read internals such as the live session ids.
func startServerRef(t *testing.T, baseURL, root string) (*Server, string, string) {
	t.Helper()
	srv := New(Config{
		APIKey:     "test",
		BaseURL:    baseURL,
		ChatModel:  "test-model",
		JudgeModel: "test-judge",
		Root:       root,
	})
	addr, err := srv.Listen()
	if err != nil {
		t.Fatal(err)
	}
	return srv, "http://" + addr.String(), srv.Token()
}

// sessionID returns the one open session's id.
func sessionID(t *testing.T, s *Server) string {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.sessions {
		return id
	}
	t.Fatal("no open session")
	return ""
}

func TestSubagentsSpawnAndSections(t *testing.T) {
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer mock.Close()
	srv, base, token := startServerRef(t, mock.URL, t.TempDir())
	openSession(t, base, token, t.TempDir())

	sid := sessionID(t, srv)

	// Spawn two: one running, one that we will finish.
	out := subsAction(t, base, token, map[string]any{
		"session_id": sid, "action": "spawn", "name": "forge", "role": "Builder",
		"task": "build the renderer", "state": "running",
	})
	if len(out.Subagents.Current) != 1 {
		t.Fatalf("want 1 current after spawn, got %d", len(out.Subagents.Current))
	}
	if out.Subagents.Current[0].Name != "forge" {
		t.Fatalf("wrong subagent in current: %+v", out.Subagents.Current[0])
	}

	doneID := out.Subagents.Current[0].ID
	subsAction(t, base, token, map[string]any{
		"session_id": sid, "action": "spawn", "name": "scribe", "state": "done",
	})

	got := subsGet(t, base, token, sid)
	if len(got.Current) != 1 || len(got.Done) != 1 {
		t.Fatalf("sections wrong: current=%d done=%d", len(got.Current), len(got.Done))
	}
	if got.Done[0].ID != "" && got.Done[0].Name != "scribe" {
		t.Fatalf("done section wrong: %+v", got.Done)
	}
	_ = doneID
}

func TestSubagentsPauseResumeMovesSections(t *testing.T) {
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer mock.Close()
	srv, base, token := startServerRef(t, mock.URL, t.TempDir())
	openSession(t, base, token, t.TempDir())
	sid := sessionID(t, srv)

	out := subsAction(t, base, token, map[string]any{
		"session_id": sid, "action": "spawn", "name": "forge",
		"role": "Builder", "state": "running",
	})
	id := out.Subagents.Current[0].ID

	paused := subsAction(t, base, token, map[string]any{
		"session_id": sid, "action": "pause", "id": id,
	})
	if len(paused.Subagents.Paused) != 1 || len(paused.Subagents.Current) != 0 {
		t.Fatalf("pause did not move to paused: %+v", paused.Subagents)
	}

	resumed := subsAction(t, base, token, map[string]any{
		"session_id": sid, "action": "resume", "id": id,
	})
	if len(resumed.Subagents.Current) != 1 || len(resumed.Subagents.Paused) != 0 {
		t.Fatalf("resume did not move back: %+v", resumed.Subagents)
	}
	if resumed.Subagents.Current[0].State != orchestrator.StateRunning {
		t.Fatalf("resume state = %q, want running", resumed.Subagents.Current[0].State)
	}
}

func TestSubagentsProgressAndRemove(t *testing.T) {
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer mock.Close()
	srv, base, token := startServerRef(t, mock.URL, t.TempDir())
	openSession(t, base, token, t.TempDir())
	sid := sessionID(t, srv)

	out := subsAction(t, base, token, map[string]any{
		"session_id": sid, "action": "spawn", "name": "forge", "state": "running",
	})
	id := out.Subagents.Current[0].ID

	prog := subsAction(t, base, token, map[string]any{
		"session_id": sid, "action": "progress", "id": id, "done": 2, "total": 5,
	})
	if prog.Subagents.Current[0].Progress() != 0.4 {
		t.Fatalf("progress = %v, want 0.4", prog.Subagents.Current[0].Progress())
	}

	rem := subsAction(t, base, token, map[string]any{
		"session_id": sid, "action": "remove", "id": id,
	})
	if len(rem.Subagents.All) != 0 {
		t.Fatalf("remove left %d subagents", len(rem.Subagents.All))
	}
}

func TestSubagentsRejectsUnknownActionAndID(t *testing.T) {
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer mock.Close()
	srv, base, token := startServerRef(t, mock.URL, t.TempDir())
	openSession(t, base, token, t.TempDir())
	sid := sessionID(t, srv)

	// unknown action → 400
	body, _ := json.Marshal(map[string]any{"session_id": sid, "action": "explode"})
	req, _ := http.NewRequest("POST", base+"/subagents", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown action status = %d, want 400", resp.StatusCode)
	}

	// unknown id → 404
	body, _ = json.Marshal(map[string]any{"session_id": sid, "action": "pause", "id": "nope"})
	req, _ = http.NewRequest("POST", base+"/subagents", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown id status = %d, want 404", resp.StatusCode)
	}
}

// waitSub polls the board until the subagent reaches want or the deadline hits.
func waitSub(t *testing.T, srv *Server, sid, id string, want orchestrator.State) orchestrator.Subagent {
	t.Helper()
	srv.mu.Lock()
	st := srv.sessions[sid]
	srv.mu.Unlock()
	deadline := time.Now().Add(5 * time.Second)
	for {
		sub, ok := st.subs.Get(id)
		if !ok {
			t.Fatalf("subagent %s vanished", id)
		}
		if sub.State == want {
			return sub
		}
		if time.Now().After(deadline) {
			t.Fatalf("subagent state = %q, want %q", sub.State, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestSubagentsSpawnExecutesInBackground checks that POST spawn with a task
// returns immediately with the worker running, then actually runs it to done.
func TestSubagentsSpawnExecutesInBackground(t *testing.T) {
	release := make(chan struct{})
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		w.Header().Set("Content-Type", "text/event-stream")
		sse(w, `{"choices":[{"delta":{"content":"renderer built"}}]}`)
		sse(w, "[DONE]")
	}))
	defer mock.Close()
	srv, base, token := startServerRef(t, mock.URL, t.TempDir())
	openSession(t, base, token, t.TempDir())
	sid := sessionID(t, srv)

	out := subsAction(t, base, token, map[string]any{
		"session_id": sid, "action": "spawn", "name": "forge", "task": "build the renderer",
	})
	if len(out.Subagents.Current) != 1 || out.Subagents.Current[0].State != orchestrator.StateRunning {
		t.Fatalf("spawn should return the worker running: %+v", out.Subagents)
	}
	id := out.Subagents.Current[0].ID
	close(release)

	sub := waitSub(t, srv, sid, id, orchestrator.StateDone)
	if sub.Result != "renderer built" {
		t.Fatalf("result = %q, want the model output", sub.Result)
	}
}

// TestSubagentsRemoveCancelsBackgroundRun checks that removing a running
// background worker cancels its in-flight model call.
func TestSubagentsRemoveCancelsBackgroundRun(t *testing.T) {
	started := make(chan struct{}, 1)
	cancelled := make(chan struct{}, 1)
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Drain the body so the server watches the connection and cancels
		// r.Context() when the client goes away.
		io.Copy(io.Discard, r.Body)
		started <- struct{}{}
		<-r.Context().Done()
		cancelled <- struct{}{}
	}))
	defer mock.Close()
	srv, base, token := startServerRef(t, mock.URL, t.TempDir())
	openSession(t, base, token, t.TempDir())
	sid := sessionID(t, srv)

	out := subsAction(t, base, token, map[string]any{
		"session_id": sid, "action": "spawn", "name": "forge", "task": "slow work",
	})
	id := out.Subagents.Current[0].ID
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("background run never called the model")
	}
	subsAction(t, base, token, map[string]any{"session_id": sid, "action": "remove", "id": id})
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("remove did not cancel the background run")
	}
}
