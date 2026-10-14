package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func postMessage(t *testing.T, base, token string, body any) (int, string) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", base+"/message", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out)
}

// A pasted image reaches the provider as an image_url content part, and an
// image-only message (no text) is accepted.
func TestServerImageMessage(t *testing.T) {
	root := t.TempDir()
	var sawImage bool
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), `"type":"image_url"`) &&
			strings.Contains(string(raw), `data:image/png;base64,iVBORw0KGgo=`) {
			sawImage = true
		}
		w.Header().Set("Content-Type", "text/event-stream")
		sse(w, `{"choices":[{"delta":{"content":"a screenshot"}}]}`)
		sse(w, "[DONE]")
	}))
	defer mock.Close()

	base, token := startServer(t, mock.URL, root)
	openSession(t, base, token, root)
	evs := listenEvents(t, base, token)
	defer evs.close()

	code, body := postMessage(t, base, token, map[string]any{
		"text":   "",
		"images": []map[string]string{{"media_type": "image/png", "data": "iVBORw0KGgo="}},
	})
	if code != 200 {
		t.Fatalf("status %d: %s", code, body)
	}
	evs.untilDone(t)
	if !sawImage {
		t.Fatal("provider never received the image part")
	}
}

func TestServerRejectsBadImages(t *testing.T) {
	root := t.TempDir()
	base, token := startServer(t, "http://127.0.0.1:1", root)
	openSession(t, base, token, root)

	for name, img := range map[string]map[string]string{
		"type":   {"media_type": "text/html", "data": "AAAA"},
		"base64": {"media_type": "image/png", "data": "not base64!"},
	} {
		code, _ := postMessage(t, base, token, map[string]any{"text": "hi", "images": []map[string]string{img}})
		if code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", name, code)
		}
	}
	if code, _ := postMessage(t, base, token, map[string]any{"text": "  "}); code != http.StatusBadRequest {
		t.Errorf("empty message: status %d, want 400", code)
	}
}
