package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A model that streams its thinking on the OpenAI "reasoning" field (as Ollama
// does for Qwen3) must have that thinking surfaced to the UI and kept on the
// session, separately from the answer's prose.
func TestServerSurfacesReasoning(t *testing.T) {
	root := t.TempDir()
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		sse(w, `{"choices":[{"delta":{"reasoning":"Let me "}}]}`)
		sse(w, `{"choices":[{"delta":{"reasoning_content":"think."}}]}`)
		sse(w, `{"choices":[{"delta":{"content":"42"}}]}`)
		sse(w, "[DONE]")
	}))
	defer mock.Close()

	base, token := startServer(t, mock.URL, root)
	openSession(t, base, token, root)
	evs := listenEvents(t, base, token)
	defer evs.close()

	done := make(chan struct{})
	go func() { sendMessage(t, base, token, "what is 6*7?"); close(done) }()

	// The thinking arrives as its own event, never as answer prose.
	raw := evs.untilEvent(t, "reasoning")
	var re struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(raw), &re); err != nil {
		t.Fatalf("reasoning event: %v (%s)", err, raw)
	}
	tok := evs.untilEvent(t, "token")
	var te struct{ Text string }
	_ = json.Unmarshal([]byte(tok), &te)
	if strings.Contains(te.Text, "Let me") {
		t.Fatalf("thinking leaked into the answer token: %q", te.Text)
	}
	evs.untilType(t, "done")
	<-done

	// The whole thinking is persisted on the assistant message for reload.
	sess := resume(t, base, token, sessionIDFor(t, base, token, root))
	msgs, _ := sess["messages"].([]any)
	var reasoning, content string
	for _, m := range msgs {
		mm, _ := m.(map[string]any)
		if mm["role"] != "assistant" {
			continue
		}
		if r, _ := mm["reasoning"].(string); r != "" {
			reasoning = r
		}
		if c, _ := mm["content"].(string); c != "" {
			content = c
		}
	}
	if !strings.Contains(reasoning, "Let me") {
		t.Fatalf("reasoning not persisted: %q", reasoning)
	}
	if content != "42" {
		t.Fatalf("answer content = %q", content)
	}
}

// sessionIDFor returns the id of the session stored for root, so a test can
// resume it and inspect the persisted transcript.
func sessionIDFor(t *testing.T, base, token, root string) string {
	t.Helper()
	req, _ := http.NewRequest("GET", base+"/sessions", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Sessions []struct {
			ID   string `json:"id"`
			Root string `json:"root"`
		} `json:"sessions"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	for _, s := range out.Sessions {
		if s.Root == root {
			return s.ID
		}
	}
	t.Fatalf("no session for root %q", root)
	return ""
}
