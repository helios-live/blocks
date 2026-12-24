package claudecode

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/helios-live/blocks/core/internal/provider"
	"github.com/helios-live/blocks/core/internal/session"
)

func TestParse(t *testing.T) {
	stream := strings.Join([]string{
		`{"type":"system","subtype":"init","session_id":"s1"}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"Hi"}}}`,
		`{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"Hi"}]}}`,
		`{"type":"assistant","message":{"id":"m1","content":[{"type":"tool_use","id":"t1","name":"mcp__blocks__read","input":{"path":"a"}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"body"}]}]}}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"done","session_id":"s1"}`,
	}, "\n")
	var evs []Event
	sid, res, err := parse(strings.NewReader(stream), func(e Event) { evs = append(evs, e) })
	if err != nil || sid != "s1" || res == nil || res.Text != "done" {
		t.Fatalf("sid=%q res=%+v err=%v", sid, res, err)
	}
	if len(evs) != 6 {
		t.Fatalf("want 6 events, got %d: %+v", len(evs), evs)
	}
	if evs[0].Kind != "session" || evs[0].SessionID != "s1" {
		t.Fatalf("session id not announced first: %+v", evs[0])
	}
	evs = evs[1:]
	if c := evs[2].ToolCalls; len(c) != 1 || c[0].Function.Name != "read" || c[0].Function.Arguments != `{"path":"a"}` {
		t.Fatalf("tool call not decoded: %+v", evs[2])
	}
	if r := evs[3].Results; len(r) != 1 || r[0].CallID != "t1" || r[0].Content != "body" {
		t.Fatalf("tool result not decoded: %+v", evs[3])
	}
}

// Extended thinking streams on its own delta type and also appears as a
// "thinking" content block on the assistant message; both must be decoded onto
// Event.Thinking so blocks can show the model's reasoning.
func TestParseThinking(t *testing.T) {
	stream := strings.Join([]string{
		`{"type":"system","subtype":"init","session_id":"s1"}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"Weighing "}}}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"options."}}}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"Answer"}}}`,
		`{"type":"assistant","message":{"id":"m1","content":[{"type":"thinking","thinking":"Weighing options."},{"type":"text","text":"Answer"}]}}`,
		`{"type":"result","subtype":"success","result":"ok","session_id":"s1"}`,
	}, "\n")
	var evs []Event
	if _, _, err := parse(strings.NewReader(stream), func(e Event) { evs = append(evs, e) }); err != nil {
		t.Fatal(err)
	}
	if len(evs) != 6 {
		t.Fatalf("want 6 events, got %d: %+v", len(evs), evs)
	}
	if evs[0].Kind != "session" || evs[0].SessionID != "s1" {
		t.Fatalf("session id not announced first: %+v", evs[0])
	}
	evs = evs[1:]
	if evs[0].Kind != "thinking" || evs[0].Thinking != "Weighing " || evs[1].Thinking != "options." {
		t.Fatalf("thinking deltas not decoded: %+v", evs[:2])
	}
	if evs[2].Kind != "token" || evs[2].Text != "Answer" {
		t.Fatalf("answer delta not decoded: %+v", evs[2])
	}
	// The assistant message carries the whole thinking plus the answer.
	if evs[3].Kind != "assistant" || evs[3].Thinking != "Weighing options." || evs[3].Text != "Answer" {
		t.Fatalf("assistant thinking block not decoded: %+v", evs[3])
	}
}

// TestChatStreamLive checks the judge path against the real CLI. It runs only
// when BLOCKS_CLAUDE_TOKEN_FILE points at a `claude setup-token` token.
func TestChatStreamLive(t *testing.T) {
	f := os.Getenv("BLOCKS_CLAUDE_TOKEN_FILE")
	if f == "" {
		t.Skip("BLOCKS_CLAUDE_TOKEN_FILE not set")
	}
	tok, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{Token: strings.TrimSpace(string(tok))}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	res, err := r.ChatStream(ctx, provider.ChatRequest{
		Model: DefaultJudgeModel,
		Messages: []session.Message{
			{Role: session.RoleSystem, Content: `Reply with ONLY {"decision":"allow"}`},
			{Role: session.RoleUser, Content: "go"},
		},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Content, `"allow"`) {
		t.Fatalf("unexpected judge reply: %q", res.Content)
	}
}
