package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// convo is a summary of one chat-completions request a mock provider receives,
// enough for a handler to decide which scripted reply to send.
type convo struct {
	// firstUser is the text of the first user message: the user's prompt for
	// the orchestrator, or the delegated task for a subagent's own loop.
	firstUser string
	// tools counts tool-result messages, i.e. how many tool rounds have run.
	tools int
	// lastSpawnID is the subagent id from the most recent subagent spawn
	// result ("... id=<id>; ..."), or "" if none was seen.
	lastSpawnID string
}

// readConvo decodes an OpenAI-style chat request body into a convo. The body
// is restored afterwards so the handler may read it again if needed.
func readConvo(r *http.Request) convo {
	raw, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(raw))

	var body struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(raw, &body)

	var c convo
	seenUser := false
	for _, m := range body.Messages {
		text := contentText(m.Content)
		switch m.Role {
		case "user":
			if !seenUser {
				c.firstUser = text
				seenUser = true
			}
		case "tool":
			c.tools++
			if id := spawnIDFrom(text); id != "" {
				c.lastSpawnID = id
			}
		}
	}
	return c
}

// contentText flattens message content, which is either a plain string or a
// multimodal array of parts (text parts are concatenated).
func contentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		var b strings.Builder
		for _, p := range parts {
			if p.Type == "text" {
				b.WriteString(p.Text)
			}
		}
		return b.String()
	}
	return ""
}

// spawnIDFrom extracts the id from a subagent spawn result such as
// "spawned scout (Explorer) id=abc; it is running in the background...".
func spawnIDFrom(out string) string {
	if !strings.HasPrefix(out, "spawned ") {
		return ""
	}
	i := strings.Index(out, "id=")
	if i < 0 {
		return ""
	}
	rest := out[i+len("id="):]
	end := strings.IndexAny(rest, "; \n\t")
	if end >= 0 {
		rest = rest[:end]
	}
	return rest
}

// waitCall builds an SSE chunk in which the model calls the subagent tool's
// "wait" action for subID, using callID as the tool-call id.
func waitCall(callID, subID string) string {
	args, _ := json.Marshal(map[string]any{"action": "wait", "id": subID})
	chunk := map[string]any{
		"choices": []any{map[string]any{
			"delta": map[string]any{
				"tool_calls": []any{map[string]any{
					"index": 0,
					"id":    callID,
					"type":  "function",
					"function": map[string]any{
						"name":      "subagent",
						"arguments": string(args),
					},
				}},
			},
		}},
	}
	b, _ := json.Marshal(chunk)
	return string(b)
}
