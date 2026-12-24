package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/helios-live/blocks/core/internal/agent"
)

// sse writes one data line and flushes.
func sse(w http.ResponseWriter, payload string) {
	fmt.Fprintf(w, "data: %s\n\n", payload)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

type chatMsg struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatBody struct {
	Messages []chatMsg `json:"messages"`
}

func lastContent(body chatBody) string {
	if len(body.Messages) == 0 {
		return ""
	}
	return body.Messages[len(body.Messages)-1].Content
}

// TestServerReadLoop drives a full turn where the model asks to read a file
// inside the root. Policy auto-allows read, so no judge or user prompt occurs.
func TestServerReadLoop(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root+"/a.txt", "hello\n")

	step := 0
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		step++
		if step == 1 {
			sse(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read","arguments":"{\"path\":\"a.txt\"}"}}]}}]}`)
		} else {
			sse(w, `{"choices":[{"delta":{"content":"done reading"}}]}`)
		}
		sse(w, "[DONE]")
	}))
	defer mock.Close()

	base, token := startServer(t, mock.URL, root)
	openSession(t, base, token, root)

	evs := listenEvents(t, base, token)
	defer evs.close()

	sendMessage(t, base, token, "read a.txt")

	got := evs.untilDone(t)
	if !contains(got, `"type":"tool_call"`) || !contains(got, `"tool":"read"`) {
		t.Fatalf("missing tool_call; events=%v", got)
	}
	if !contains(got, `"verdict":"allow"`) {
		t.Fatalf("missing auto-allow audit; events=%v", got)
	}
	if !contains(got, `"type":"tool_result"`) {
		t.Fatalf("missing tool_result; events=%v", got)
	}
	if !contains(got, `"text":"done reading"`) {
		t.Fatalf("missing final token; events=%v", got)
	}
}

// TestServerJudgeEscalation drives a write inside root. Policy defers to the
// LLM judge for writes inside the root; the judge mock returns allow, so the
// tool runs with no user escalation.
func TestServerJudgeEscalation(t *testing.T) {
	root := t.TempDir()

	var sawJudge bool
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body chatBody
		json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "text/event-stream")

		for _, m := range body.Messages {
			if m.Role == "system" && strings.Contains(m.Content, "security referee") {
				sawJudge = true
				sse(w, `{"choices":[{"delta":{"content":"{\"decision\":\"allow\",\"risk\":\"low\",\"reason\":\"ordinary dev write inside root\"}"}}]}`)
				sse(w, "[DONE]")
				return
			}
		}
		if lastContent(body) == "write b.txt" {
			sse(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_2","type":"function","function":{"name":"write","arguments":"{\"path\":\"b.txt\",\"content\":\"hi\"}"}}]}}]}`)
		} else {
			sse(w, `{"choices":[{"delta":{"content":"wrote it"}}]}`)
		}
		sse(w, "[DONE]")
	}))
	defer mock.Close()

	base, token := startServer(t, mock.URL, root)
	openSession(t, base, token, root)

	evs := listenEvents(t, base, token)
	defer evs.close()

	sendMessage(t, base, token, "write b.txt")

	got := evs.untilDone(t)
	if !sawJudge {
		t.Fatal("judge was never consulted for in-root write")
	}
	if !contains(got, `"layer":"judge"`) || !contains(got, `"verdict":"allow"`) {
		t.Fatalf("judge allow not surfaced; events=%v", got)
	}
	if !contains(got, `"type":"tool_result"`) {
		t.Fatalf("write did not run; events=%v", got)
	}
	if readFile(t, root+"/b.txt") != "hi" {
		t.Fatalf("file not written")
	}
	if !contains(got, `"text":"wrote it"`) {
		t.Fatalf("missing final answer; events=%v", got)
	}
}

// TestServerUserEscalation drives a bash command that policy defers to the
// judge. The judge is uncertain and returns ask, so the turn pauses on a
// permission_request; the UI approves via POST /permission and the command runs.
func TestServerUserEscalation(t *testing.T) {
	root := t.TempDir()

	step := 0
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body chatBody
		json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "text/event-stream")

		for _, m := range body.Messages {
			if m.Role == "system" && strings.Contains(m.Content, "security referee") {
				sse(w, `{"choices":[{"delta":{"content":"{\"decision\":\"ask\",\"risk\":\"medium\",\"reason\":\"unrecognized command\"}"}}]}`)
				sse(w, "[DONE]")
				return
			}
		}
		step++
		if step == 1 {
			sse(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_3","type":"function","function":{"name":"bash","arguments":"{\"command\":\"customtool --do-it\"}"}}]}}]}`)
		} else {
			sse(w, `{"choices":[{"delta":{"content":"command finished"}}]}`)
		}
		sse(w, "[DONE]")
	}))
	defer mock.Close()

	base, token := startServer(t, mock.URL, root)
	openSession(t, base, token, root)

	evs := listenEvents(t, base, token)
	defer evs.close()

	// Run the turn in the background; it will block awaiting approval.
	done := make(chan struct{})
	go func() {
		sendMessage(t, base, token, "run customtool")
		close(done)
	}()

	// Wait for the permission_request event, then approve it.
	id := evs.untilType(t, "permission_request")
	if id == "" {
		t.Fatal("no permission request id")
	}
	approve(t, base, token, id, true, true)

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("turn did not complete after approval")
	}

	got := evs.drain()
	if !contains(got, `"type":"tool_result"`) {
		t.Fatalf("approved command did not run; events=%v", got)
	}
	if !contains(got, `"text":"command finished"`) {
		t.Fatalf("missing final answer; events=%v", got)
	}
}

// TestServerUserDenial drives a command that escalates, then the UI denies it.
// The turn must still complete with a surfaced deny (tool_result) so the chat
// never hangs on a pending card.
func TestServerUserDenial(t *testing.T) {
	root := t.TempDir()

	step := 0
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body chatBody
		json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "text/event-stream")

		for _, m := range body.Messages {
			if m.Role == "system" && strings.Contains(m.Content, "security referee") {
				sse(w, `{"choices":[{"delta":{"content":"{\"decision\":\"ask\",\"risk\":\"medium\",\"reason\":\"unrecognized command\"}"}}]}`)
				sse(w, "[DONE]")
				return
			}
		}
		step++
		if step == 1 {
			sse(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_d","type":"function","function":{"name":"bash","arguments":"{\"command\":\"customtool --do-it\"}"}}]}}]}`)
		} else {
			sse(w, `{"choices":[{"delta":{"content":"understood, skipping it"}}]}`)
		}
		sse(w, "[DONE]")
	}))
	defer mock.Close()

	base, token := startServer(t, mock.URL, root)
	openSession(t, base, token, root)

	evs := listenEvents(t, base, token)
	defer evs.close()

	done := make(chan struct{})
	go func() {
		sendMessage(t, base, token, "run customtool")
		close(done)
	}()

	id := evs.untilType(t, "permission_request")
	approve(t, base, token, id, false, false)

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("turn did not complete after denial")
	}

	got := evs.drain()
	if !contains(got, `"type":"tool_result"`) {
		t.Fatalf("denial did not produce a tool_result; events=%v", got)
	}
	if !contains(got, `"layer":"user"`) || !contains(got, `"verdict":"deny"`) {
		t.Fatalf("denial not surfaced as user deny audit; events=%v", got)
	}
	if !contains(got, `"text":"understood, skipping it"`) {
		t.Fatalf("missing final answer after denial; events=%v", got)
	}
}

// TestServerEditDiffPreview drives an in-root edit that the judge escalates.
// The permission_request must carry a line diff so the approval card can show
// the change before it happens.
func TestServerEditDiffPreview(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root+"/e.txt", "one\ntwo\nthree\n")

	step := 0
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body chatBody
		json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "text/event-stream")

		for _, m := range body.Messages {
			if m.Role == "system" && strings.Contains(m.Content, "security referee") {
				sse(w, `{"choices":[{"delta":{"content":"{\"decision\":\"ask\",\"risk\":\"medium\",\"reason\":\"confirm the edit\"}"}}]}`)
				sse(w, "[DONE]")
				return
			}
		}
		step++
		if step == 1 {
			sse(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_e","type":"function","function":{"name":"edit","arguments":"{\"path\":\"e.txt\",\"old_string\":\"two\",\"new_string\":\"TWO\"}"}}]}}]}`)
		} else {
			sse(w, `{"choices":[{"delta":{"content":"edited"}}]}`)
		}
		sse(w, "[DONE]")
	}))
	defer mock.Close()

	base, token := startServer(t, mock.URL, root)
	openSession(t, base, token, root)

	evs := listenEvents(t, base, token)
	defer evs.close()

	done := make(chan struct{})
	go func() {
		sendMessage(t, base, token, "edit e.txt")
		close(done)
	}()

	req := evs.untilEvent(t, "permission_request")
	if req == "" {
		t.Fatal("no permission_request")
	}
	for _, want := range []string{`"kind":"-"`, `"text":"two"`, `"kind":"+"`, `"text":"TWO"`} {
		if !strings.Contains(req, want) {
			t.Fatalf("permission_request diff missing %s; event=%s", want, req)
		}
	}
	// The file must be untouched while the request is pending.
	if readFile(t, root+"/e.txt") != "one\ntwo\nthree\n" {
		t.Fatal("file changed before approval")
	}

	approve(t, base, token, field(req, "call_id"), true, false)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("turn did not complete after approval")
	}
	if readFile(t, root+"/e.txt") != "one\nTWO\nthree\n" {
		t.Fatalf("edit not applied: %q", readFile(t, root+"/e.txt"))
	}
}

// TestServerTodoLoop drives a todo tool call. The plan is session state, so the
// turn must emit a "todos" event (to update the UI) and /resume must return the
// persisted list so it survives a restart.
func TestServerTodoLoop(t *testing.T) {
	root := t.TempDir()

	step := 0
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		step++
		if step == 1 {
			args := `{\"todos\":[{\"content\":\"Plan\",\"status\":\"completed\"},{\"content\":\"Build\",\"status\":\"in_progress\",\"activeForm\":\"Building\"}]}`
			sse(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_t1","type":"function","function":{"name":"todo","arguments":"`+args+`"}}]}}]}`)
		} else {
			sse(w, `{"choices":[{"delta":{"content":"plan set"}}]}`)
		}
		sse(w, "[DONE]")
	}))
	defer mock.Close()

	base, token := startServer(t, mock.URL, root)
	openSession(t, base, token, root)

	evs := listenEvents(t, base, token)
	defer evs.close()

	sendMessage(t, base, token, "plan the work")

	got := evs.untilDone(t)
	if !contains(got, `"type":"todos"`) {
		t.Fatalf("missing todos event; events=%v", got)
	}
	if !contains(got, `"content":"Build"`) || !contains(got, `"status":"in_progress"`) {
		t.Fatalf("todos event missing task list; events=%v", got)
	}
	if !contains(got, `"type":"tool_result"`) || !contains(got, `"tool":"todo"`) {
		t.Fatalf("missing todo tool_result; events=%v", got)
	}

	// The list must survive a reload via /resume.
	sid := ""
	for _, line := range got {
		if v := field(line, "session_id"); v != "" {
			sid = v
			break
		}
	}
	if sid == "" {
		t.Fatalf("no session_id in events; events=%v", got)
	}
	j := resume(t, base, token, sid)
	todos, ok := j["todos"].([]any)
	if !ok || len(todos) != 2 {
		t.Fatalf("resume todos = %v, want 2 items", j["todos"])
	}
	first, _ := todos[0].(map[string]any)
	if first["content"] != "Plan" || first["status"] != "completed" {
		t.Fatalf("resume todo[0] = %v", todos[0])
	}
}

// TestServerJudgeDenialFeedsBack drives a tool call the policy denies outright
// (reading a file through sed). The denial must be returned to the model as a tool
// result carrying the reason, and the turn must continue to a final answer
// instead of stopping.
func TestServerJudgeDenialFeedsBack(t *testing.T) {
	root := t.TempDir()

	step := 0
	var sawDenial string
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body chatBody
		json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "text/event-stream")

		for _, m := range body.Messages {
			if m.Role == "system" && strings.Contains(m.Content, "security referee") {
				sse(w, `{"choices":[{"delta":{"content":"{\"decision\":\"deny\",\"risk\":\"high\",\"reason\":\"judge\"}"}}]}`)
				sse(w, "[DONE]")
				return
			}
		}
		if c := lastContent(body); strings.Contains(c, "Blocked by") {
			sawDenial = c
		}
		step++
		if step == 1 {
			sse(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_deny","type":"function","function":{"name":"bash","arguments":"{\"command\":\"sed -n 1p notes.txt\"}"}}]}}]}`)
		} else {
			sse(w, `{"choices":[{"delta":{"content":"cannot run that, adapting"}}]}`)
		}
		sse(w, "[DONE]")
	}))
	defer mock.Close()

	base, token := startServer(t, mock.URL, root)
	openSession(t, base, token, root)

	evs := listenEvents(t, base, token)
	defer evs.close()

	sendMessage(t, base, token, "show the first line")

	got := evs.untilDone(t)
	if !contains(got, `"type":"tool_result"`) {
		t.Fatalf("denied call produced no tool_result; events=%v", got)
	}
	if sawDenial == "" || !strings.Contains(sawDenial, "use the read/edit/write tools") {
		t.Fatalf("denial reason not fed back to model; saw=%q", sawDenial)
	}
	if !contains(got, `"text":"cannot run that, adapting"`) {
		t.Fatalf("turn did not continue after denial; events=%v", got)
	}
}

// TestServerQueuedMessageNextRound verifies that a message sent while the agent
// is mid-turn is queued and folded into the next round of the same run, rather
// than requiring the user to stop and restart the agent.
func TestServerQueuedMessageNextRound(t *testing.T) {
	root := t.TempDir()

	step := 0
	sawSecond := false
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body chatBody
		json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "text/event-stream")

		for _, m := range body.Messages {
			if m.Role == "system" && strings.Contains(m.Content, "security referee") {
				sse(w, `{"choices":[{"delta":{"content":"{\"decision\":\"ask\",\"risk\":\"medium\",\"reason\":\"unrecognized command\"}"}}]}`)
				sse(w, "[DONE]")
				return
			}
		}
		step++
		if step == 1 {
			sse(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_q","type":"function","function":{"name":"bash","arguments":"{\"command\":\"customtool --do-it\"}"}}]}}]}`)
			sse(w, "[DONE]")
			return
		}
		// Any later round must already see the queued message in the transcript.
		for _, m := range body.Messages {
			if m.Role == "user" && m.Content == "second message" {
				sawSecond = true
			}
		}
		sse(w, `{"choices":[{"delta":{"content":"handled both"}}]}`)
		sse(w, "[DONE]")
	}))
	defer mock.Close()

	base, token := startServer(t, mock.URL, root)
	openSession(t, base, token, root)

	evs := listenEvents(t, base, token)
	defer evs.close()

	done := make(chan struct{})
	go func() {
		sendMessage(t, base, token, "first message")
		close(done)
	}()

	// While the first turn is blocked awaiting approval, queue a second message.
	id := evs.untilType(t, "permission_request")
	if id == "" {
		t.Fatal("no permission request id")
	}
	sendMessage(t, base, token, "second message")
	approve(t, base, token, id, true, true)

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("turn did not complete after approval")
	}

	got := evs.drain()
	if !sawSecond {
		t.Fatalf("queued message was not folded into the next round; events=%v", got)
	}
	if !contains(got, `"type":"user"`) || !contains(got, `"text":"second message"`) {
		t.Fatalf("missing user event for queued message; events=%v", got)
	}
	if !contains(got, `"text":"handled both"`) {
		t.Fatalf("missing final answer; events=%v", got)
	}
}

// --- helpers ---
func startServer(t *testing.T, baseURL, root string) (string, string) {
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
	return "http://" + addr.String(), srv.Token()
}

func openSession(t *testing.T, base, token, root string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"root": root})
	req, _ := http.NewRequest("POST", base+"/session", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("session status %d", resp.StatusCode)
	}
}

func sendMessage(t *testing.T, base, token, text string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"text": text})
	req, _ := http.NewRequest("POST", base+"/message", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("message status %d", resp.StatusCode)
	}
}

// resume loads a stored session and returns the decoded JSON payload.
func resume(t *testing.T, base, token, id string) map[string]any {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"id": id})
	req, _ := http.NewRequest("POST", base+"/resume", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("resume status %d", resp.StatusCode)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("resume decode: %v", err)
	}
	return out
}

type eventStream struct {
	cancel context.CancelFunc
	lines  chan string
}

func listenEvents(t *testing.T, base, token string) *eventStream {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", base+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	out := make(chan string, 256)
	go func() {
		defer close(out)
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "data:") {
				out <- strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			}
		}
	}()
	return &eventStream{cancel: cancel, lines: out}
}

func (e *eventStream) untilDone(t *testing.T) []string {
	t.Helper()
	var got []string
	deadline := time.After(10 * time.Second)
	for {
		select {
		case line, ok := <-e.lines:
			if !ok {
				return got
			}
			got = append(got, line)
			if field(line, "type") == "done" || field(line, "type") == "error" {
				return got
			}
		case <-deadline:
			t.Fatalf("timed out waiting for done; events=%v", got)
		}
	}
}

func (e *eventStream) close() { e.cancel() }

// untilType blocks until an event with the given type arrives, returning its
// call_id (if any).
func (e *eventStream) untilType(t *testing.T, typ string) string {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case line, ok := <-e.lines:
			if !ok {
				return ""
			}
			if field(line, "type") == typ {
				return field(line, "call_id")
			}
		case <-deadline:
			t.Fatalf("timed out waiting for event %q", typ)
		}
	}
}

// untilEvent blocks until an event with the given type arrives and returns the
// raw payload.
func (e *eventStream) untilEvent(t *testing.T, typ string) string {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case line, ok := <-e.lines:
			if !ok {
				return ""
			}
			if field(line, "type") == typ {
				return line
			}
		case <-deadline:
			t.Fatalf("timed out waiting for event %q", typ)
		}
	}
}

// drain collects remaining events until done/error or timeout.
func (e *eventStream) drain() []string {
	var got []string
	deadline := time.After(5 * time.Second)
	for {
		select {
		case line, ok := <-e.lines:
			if !ok {
				return got
			}
			got = append(got, line)
			if tp := field(line, "type"); tp == "done" || tp == "error" {
				return got
			}
		case <-deadline:
			return got
		}
	}
}

func approve(t *testing.T, base, token, id string, allow, remember bool) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"id": id, "allow": allow, "remember": remember})
	req, _ := http.NewRequest("POST", base+"/permission", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("permission status %d", resp.StatusCode)
	}
}

// field extracts a top-level string field from an SSE JSON payload.
func field(data, key string) string {
	var m map[string]any
	if err := json.Unmarshal([]byte(data), &m); err != nil {
		return data
	}
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func contains(list []string, substr string) bool {
	for _, s := range list {
		if strings.Contains(s, substr) {
			return true
		}
	}
	return false
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

var _ = agent.Event{}
