package provider

import (
	"encoding/json"
	"testing"

	"github.com/helios-live/blocks/core/internal/session"
)

// A user message with images is sent as OpenAI content parts; plain messages
// keep string content, and empty content stays omitted (tool-call turns).
func TestChatRequestImageParts(t *testing.T) {
	req := ChatRequest{Model: "m", Messages: []session.Message{
		{Role: session.RoleSystem, Content: "sys"},
		{Role: session.RoleUser, Content: "what is this?", Images: []session.Image{{MediaType: "image/png", Data: "AAAA"}}},
		{Role: session.RoleAssistant, ToolCalls: []session.ToolCall{{ID: "c1", Type: "function", Function: session.ToolCallFunc{Name: "read", Arguments: "{}"}}}},
	}}
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.Model != "m" || len(got.Messages) != 3 {
		t.Fatalf("bad request: %s", b)
	}
	if string(got.Messages[0].Content) != `"sys"` {
		t.Errorf("system content = %s", got.Messages[0].Content)
	}
	var parts []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		ImageURL struct {
			URL string `json:"url"`
		} `json:"image_url"`
	}
	if err := json.Unmarshal(got.Messages[1].Content, &parts); err != nil {
		t.Fatalf("user content not parts: %s", got.Messages[1].Content)
	}
	if len(parts) != 2 || parts[0].Type != "text" || parts[0].Text != "what is this?" ||
		parts[1].Type != "image_url" || parts[1].ImageURL.URL != "data:image/png;base64,AAAA" {
		t.Errorf("parts = %+v", parts)
	}
	if got.Messages[2].Content != nil {
		t.Errorf("assistant tool-call content should be omitted, got %s", got.Messages[2].Content)
	}
}
