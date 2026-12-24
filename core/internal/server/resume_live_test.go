package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Resuming a session whose turn is still in flight must attach to the live
// state rather than replace it with a fresh idle copy loaded from disk.
// Otherwise /status reports idle, Stop and approvals reach nothing, and the
// running turn is orphaned with no indication in the UI.
func TestResumeWhileRunningKeepsLiveState(t *testing.T) {
	configDirOverride = t.TempDir()
	defer func() { configDirOverride = testConfigDir }()
	root := t.TempDir()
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
		for _, m := range body.Messages {
			if m.Role == "tool" {
				sse(w, `{"choices":[{"delta":{"content":"finished"}}]}`)
				sse(w, "[DONE]")
				return
			}
		}
		sse(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_live","type":"function","function":{"name":"bash","arguments":"{\"command\":\"customtool --x\"}"}}]}}]}`)
		sse(w, "[DONE]")
	}))
	defer mock.Close()

	base, token := startServer(t, mock.URL, root)
	openSession(t, base, token, root)
	evs := listenEvents(t, base, token)
	defer evs.close()

	done := make(chan struct{})
	go func() {
		sendMessage(t, base, token, "in-flight turn")
		close(done)
	}()

	// The turn is now blocked awaiting approval.
	permID := evs.untilType(t, "permission_request")
	if permID == "" {
		t.Fatal("no permission request id")
	}

	req, _ := http.NewRequest("GET", base+"/sessions", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Open []string `json:"open"`
	}
	json.NewDecoder(resp.Body).Decode(&list)
	resp.Body.Close()
	if len(list.Open) != 1 {
		t.Fatalf("open sessions = %v", list.Open)
	}
	sid := list.Open[0]

	r := resume(t, base, token, sid)
	if r["running"] != true {
		t.Errorf("resume running = %v, want true", r["running"])
	}
	if r["pending"] == nil {
		t.Errorf("resume pending = nil, want the blocked approval")
	}
	raw, _ := json.Marshal(r["messages"])
	if !strings.Contains(string(raw), "in-flight turn") {
		t.Errorf("resume messages lack the in-flight user message: %s", raw)
	}

	req, _ = http.NewRequest("GET", base+"/status?session_id="+sid, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var st map[string]any
	json.NewDecoder(resp.Body).Decode(&st)
	resp.Body.Close()
	if st["running"] != true {
		t.Errorf("/status after resume running = %v, want true", st["running"])
	}

	// The approval must still reach the blocked turn, which then completes.
	b, _ := json.Marshal(map[string]any{"id": permID, "allow": true, "session_id": sid})
	req, _ = http.NewRequest("POST", base+"/permission", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var pr map[string]any
	json.NewDecoder(resp.Body).Decode(&pr)
	resp.Body.Close()
	if pr["ok"] != true {
		t.Fatalf("approval after resume ok = %v, want true", pr["ok"])
	}

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("turn did not complete after approval")
	}
}
