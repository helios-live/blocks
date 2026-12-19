package agent

import (
	"os"
	"testing"
)

func init() { countExact = false }

// TestExactCountsLive hits the real count_tokens endpoint; it runs only
// with BLOCKS_COUNT_TOKEN set to a Claude OAuth token.
func TestExactCountsLive(t *testing.T) {
	tok := os.Getenv("BLOCKS_COUNT_TOKEN")
	if tok == "" {
		t.Skip("BLOCKS_COUNT_TOKEN not set")
	}
	sys := ContextSection{Items: []ContextItem{{ID: "s", Content: "You are a helpful assistant. Answer briefly."}}}
	msgs := ContextSection{Items: []ContextItem{{ID: "m", Content: "Bună ziua! Ce mai faci? func main() { fmt.Println(\"hi\") }"}}}
	tl := ContextSection{Items: []ContextItem{
		{ID: "t1", Content: `{"type":"function","function":{"name":"js","description":"Run JavaScript","parameters":{"type":"object","properties":{"code":{"type":"string"}},"required":["code"]}}}`},
		{ID: "t2", Content: `{"type":"function","function":{"name":"echo","description":"Echo text back","parameters":{"type":"object","properties":{"text":{"type":"string"}}}}}`},
	}}
	var mem ContextSection
	exactCounts(tok, "opus", &sys, &tl, &msgs, &mem)
	for _, it := range append(append(sys.Items, msgs.Items...), tl.Items...) {
		t.Logf("%s exact=%v tokens=%d est=%d", it.ID, it.Exact, it.Tokens, EstimateTokens(it.Content))
		if !it.Exact || it.Tokens <= 0 {
			t.Errorf("%s not counted", it.ID)
		}
	}
	t.Logf("tools preamble %d", tl.extra)
}
