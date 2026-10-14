package server

import (
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
)

// A tiny but valid PNG header is enough for content-type checks.
var pngBytes = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")

func TestFileRawServesBytes(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "shot.png"), pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	base, token := startServer(t, "http://127.0.0.1:1", root)
	openSession(t, base, token, root)

	get := func(path string) *http.Response {
		req, _ := http.NewRequest("GET", base+"/file?raw=1&path="+url.QueryEscape(path), nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	resp := get("shot.png")
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "image/png" {
		t.Fatalf("content-type %q", ct)
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("missing nosniff")
	}
	b, _ := io.ReadAll(resp.Body)
	if string(b) != string(pngBytes) {
		t.Fatalf("body mismatch: %q", b)
	}

	// Paths outside the project root stay off limits.
	out := get("../../etc/passwd")
	out.Body.Close()
	if out.StatusCode == 200 {
		t.Fatal("escaped the project root")
	}

	// Without the token nothing is served.
	req, _ := http.NewRequest("GET", base+"/file?raw=1&path=shot.png", nil)
	noauth, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	noauth.Body.Close()
	if noauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status %d", noauth.StatusCode)
	}
}
