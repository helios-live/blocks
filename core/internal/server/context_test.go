package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/helios-live/blocks/core/internal/agent"
)

// TestContextEndpoint runs one turn, then checks the context breakdown: the
// window comes from the catalogue, the provider's reported prompt tokens are
// kept, and each item's exact text is served on request.
func TestContextEndpoint(t *testing.T) {
	root := t.TempDir()
	var chosen string
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			fmt.Fprintf(w, `{"data":[{"id":%q,"context_length":400000}]}`, chosen)
			return
		}
		var body struct{ Model string }
		json.NewDecoder(r.Body).Decode(&body)
		chosen = body.Model
		w.Header().Set("Content-Type", "text/event-stream")
		sse(w, `{"choices":[{"delta":{"content":"hi back"}}]}`)
		sse(w, `{"choices":[],"usage":{"prompt_tokens":4321,"completion_tokens":3,"total_tokens":4324}}`)
		sse(w, "[DONE]")
	}))
	defer mock.Close()

	base, token := startServer(t, mock.URL, root)
	openSession(t, base, token, root)
	evs := listenEvents(t, base, token)
	defer evs.close()
	sendMessage(t, base, token, "hello context")
	evs.untilDone(t)

	get := func(q string) (*http.Response, []byte) {
		req, _ := http.NewRequest("GET", base+"/context"+q, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}

	resp, raw := get("")
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, raw)
	}
	var out struct {
		Report agent.ContextReport
		Window int
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if out.Window != 400000 {
		t.Errorf("window %d (model %q)", out.Window, chosen)
	}
	if out.Report.Measured != 4321 {
		t.Errorf("measured %d", out.Report.Measured)
	}
	var msgID string
	for _, s := range out.Report.Sections {
		for _, it := range s.Items {
			if it.Content != "" {
				t.Errorf("list leaks content of %s", it.ID)
			}
			if s.Key == "messages" && it.Label == "user" {
				msgID = it.ID
			}
		}
	}
	if msgID == "" {
		t.Fatalf("no user message in %s", raw)
	}
	resp, raw = get("?item=" + msgID)
	var it agent.ContextItem
	json.Unmarshal(raw, &it)
	if resp.StatusCode != 200 || it.Content != "hello context" {
		t.Errorf("item: %d %s", resp.StatusCode, raw)
	}
	if resp, _ := get("?item=nope"); resp.StatusCode != 404 {
		t.Errorf("unknown item: %d", resp.StatusCode)
	}
}
