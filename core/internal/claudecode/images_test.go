package claudecode

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/helios-live/blocks/core/internal/session"
)

func TestUserMessageJSON(t *testing.T) {
	s, err := userMessageJSON("look", []session.Image{{MediaType: "image/jpeg", Data: "QUJD"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(s, "\n") || strings.Count(s, "\n") != 1 {
		t.Fatalf("want exactly one JSON line, got %q", s)
	}
	var m struct {
		Type    string `json:"type"`
		Message struct {
			Role    string `json:"role"`
			Content []struct {
				Type   string `json:"type"`
				Text   string `json:"text"`
				Source struct {
					Type      string `json:"type"`
					MediaType string `json:"media_type"`
					Data      string `json:"data"`
				} `json:"source"`
			} `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	c := m.Message.Content
	if m.Type != "user" || m.Message.Role != "user" || len(c) != 2 ||
		c[0].Type != "text" || c[0].Text != "look" ||
		c[1].Type != "image" || c[1].Source.Type != "base64" || c[1].Source.MediaType != "image/jpeg" || c[1].Source.Data != "QUJD" {
		t.Errorf("unexpected message: %s", s)
	}

	// Image-only prompts carry no empty text block.
	s, _ = userMessageJSON("  ", []session.Image{{MediaType: "image/png", Data: "QUJD"}})
	if strings.Contains(s, `"type":"text"`) {
		t.Errorf("blank text should be dropped: %s", s)
	}
}
