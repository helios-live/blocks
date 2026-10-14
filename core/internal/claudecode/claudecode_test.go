package claudecode

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alex/blocks/core/internal/provider"
	"github.com/alex/blocks/core/internal/session"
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
	if len(evs) != 5 {
		t.Fatalf("want 5 events, got %d: %+v", len(evs), evs)
	}
	if c := evs[2].ToolCalls; len(c) != 1 || c[0].Function.Name != "read" || c[0].Function.Arguments != `{"path":"a"}` {
		t.Fatalf("tool call not decoded: %+v", evs[2])
	}
	if r := evs[3].Results; len(r) != 1 || r[0].CallID != "t1" || r[0].Content != "body" {
		t.Fatalf("tool result not decoded: %+v", evs[3])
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
