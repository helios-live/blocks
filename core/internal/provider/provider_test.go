package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/helios-live/blocks/core/internal/session"
)

func TestChatStreamContent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("auth header = %q", got)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hel\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"lo\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"usage\":{\"total_tokens\":5}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "test-key")
	var streamed string
	res, err := c.ChatStream(context.Background(), ChatRequest{
		Model:    "m",
		Messages: []session.Message{{Role: session.RoleUser, Content: "hi"}},
	}, func(d Delta) { streamed += d.Content })
	if err != nil {
		t.Fatal(err)
	}
	if res.Content != "Hello" || streamed != "Hello" {
		t.Fatalf("content=%q streamed=%q", res.Content, streamed)
	}
	if res.Usage == nil || res.Usage.TotalTokens != 5 {
		t.Fatalf("usage not captured: %+v", res.Usage)
	}
}

func TestChatStreamToolCalls(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		// Tool call arguments arrive split across chunks.
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\"}}]}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"\\\"a.txt\\\"}\"}}]}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "k")
	res, err := c.ChatStream(context.Background(), ChatRequest{Model: "m"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.ToolCalls) != 1 {
		t.Fatalf("want 1 tool call, got %d", len(res.ToolCalls))
	}
	tc := res.ToolCalls[0]
	if tc.ID != "call_1" || tc.Function.Name != "read" || tc.Function.Arguments != `{"path":"a.txt"}` {
		t.Fatalf("bad tool call: %+v", tc)
	}
}

// Thinking arrives on its own stream field (before the answer) and must reach
// the caller both on the aggregated result and as a streamed delta, so the UI
// can show it — it must never be mixed into Content.
func TestChatStreamReasoning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning\":\"Let me \"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"think.\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"4\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "k")
	var streamed, reasoning string
	res, err := c.ChatStream(context.Background(), ChatRequest{Model: "m"}, func(d Delta) {
		streamed += d.Content
		reasoning += d.Reasoning
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Reasoning != "Let me think." {
		t.Fatalf("aggregated reasoning = %q", res.Reasoning)
	}
	if reasoning != "Let me think." {
		t.Fatalf("streamed reasoning = %q", reasoning)
	}
	// The answer must stay separate from the thinking.
	if res.Content != "4" || streamed != "4" {
		t.Fatalf("content=%q streamed=%q", res.Content, streamed)
	}
}

func TestListModels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			t.Errorf("path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":[{"id":"anthropic/claude-sonnet-4.5","name":"Claude Sonnet 4.5","context_length":200000}]}`)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "k")
	models, err := c.ListModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 1 || models[0].ID != "anthropic/claude-sonnet-4.5" || models[0].ContextLength != 200000 {
		t.Fatalf("models = %+v", models)
	}
}

func TestChatStreamError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad key", http.StatusUnauthorized)
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "k")
	if _, err := c.ChatStream(context.Background(), ChatRequest{Model: "m"}, nil); err == nil {
		t.Fatal("expected error on 401")
	}
}

// captureBody runs one request against a stub server and returns the decoded
// JSON body, so tests can assert on the exact wire format.
func captureBody(t *testing.T, c *Client, req ChatRequest) map[string]any {
	t.Helper()
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	c.BaseURL = srv.URL
	if _, err := c.ChatStream(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	return got
}

// systemContent pulls the system message out of a decoded request body.
func systemContent(t *testing.T, body map[string]any) string {
	t.Helper()
	msgs, _ := body["messages"].([]any)
	if len(msgs) == 0 {
		t.Fatal("no messages in request")
	}
	first, _ := msgs[0].(map[string]any)
	if first["role"] != "system" {
		t.Fatalf("first message role = %v, want system", first["role"])
	}
	s, _ := first["content"].(string)
	return s
}

func TestReasonAppendedToSystemMessage(t *testing.T) {
	c := NewClient("http://x", "k")
	c.Reason = "/no_think"
	got := captureBody(t, c, ChatRequest{
		Model: "m",
		Messages: []session.Message{
			{Role: session.RoleSystem, Content: "You are blocks."},
			{Role: session.RoleUser, Content: "hi"},
		},
	})
	if s := systemContent(t, got); s != "You are blocks. /no_think" {
		t.Fatalf("system = %q", s)
	}
	// The user message must be untouched.
	msgs := got["messages"].([]any)
	user := msgs[1].(map[string]any)
	if user["content"] != "hi" {
		t.Fatalf("user content = %v", user["content"])
	}
}

func TestReasonAddedWhenNoSystemMessage(t *testing.T) {
	c := NewClient("http://x", "k")
	c.Reason = "/no_think"
	got := captureBody(t, c, ChatRequest{
		Model:    "m",
		Messages: []session.Message{{Role: session.RoleUser, Content: "hi"}},
	})
	if s := systemContent(t, got); s != "/no_think" {
		t.Fatalf("system = %q", s)
	}
}

// The assistant's thinking is kept on the session for display, but it must
// never reach the model: not as a reasoning field, and not mixed into the
// content of an earlier turn.
func TestReasoningNeverReachesTheRequest(t *testing.T) {
	c := NewClient("http://x", "k")
	req := ChatRequest{
		Model: "m",
		Messages: []session.Message{
			{Role: session.RoleSystem, Content: "sys"},
			{Role: session.RoleUser, Content: "what is 6*7?"},
			{Role: session.RoleAssistant, Content: "42", Reasoning: "Let me think. 6*7=42."},
			{Role: session.RoleUser, Content: "and 6*8?"},
		},
	}
	got := captureBody(t, c, req)

	msgs := got["messages"].([]any)
	for i, raw := range msgs {
		m := raw.(map[string]any)
		for key := range m {
			if strings.Contains(strings.ToLower(key), "reason") {
				t.Fatalf("message %d has reasoning field %q: %+v", i, key, m)
			}
		}
	}
	// Nothing from the thinking may appear anywhere in the body.
	if body, err := json.Marshal(got); err == nil && strings.Contains(string(body), "Let me think") {
		t.Fatalf("reasoning leaked into the request body: %s", body)
	}
	// The assistant turn itself is still replayed, minus its thinking.
	assistant := msgs[2].(map[string]any)
	if assistant["role"] != "assistant" || assistant["content"] != "42" {
		t.Fatalf("assistant message = %+v", assistant)
	}
}

// A request-level switch must win over the client default, and no switch at all
// must leave the system message exactly as the agent wrote it.
func TestReasonPrecedence(t *testing.T) {
	c := NewClient("http://x", "k")
	c.Reason = "/no_think"
	got := captureBody(t, c, ChatRequest{
		Model:    "m",
		Reason:   "/think",
		Messages: []session.Message{{Role: session.RoleSystem, Content: "sys"}},
	})
	if s := systemContent(t, got); s != "sys /think" {
		t.Fatalf("request Reason should win: %q", s)
	}

	plain := captureBody(t, NewClient("http://x", "k"), ChatRequest{
		Model:    "m",
		Messages: []session.Message{{Role: session.RoleSystem, Content: "sys"}},
	})
	if s := systemContent(t, plain); s != "sys" {
		t.Fatalf("no switch should leave system alone: %q", s)
	}
}
