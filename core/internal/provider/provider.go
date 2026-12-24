// Package provider implements an OpenAI-compatible chat client with streaming
// and tool calling. It targets any endpoint that speaks the OpenAI wire format:
// OpenRouter by default, or a local runtime such as Ollama's /v1 route.
package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/helios-live/blocks/core/internal/session"
)

type ToolSchema struct {
	Type     string      `json:"type"`
	Function FunctionDef `json:"function"`
}

type FunctionDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type ChatRequest struct {
	Model    string            `json:"model"`
	Messages []session.Message `json:"messages"`
	Tools    []ToolSchema      `json:"tools,omitempty"`
	Stream   bool              `json:"stream"`
	// Reason dropped into the system message as a "/no_think"-style switch.
	// Local Qwen3 builds reason on every token unless told otherwise, which
	// makes them unusably slow for tool loops, so the local provider sets this.
	// It is appended to the system message rather than sent as a request field
	// because Ollama's think/reasoning_effort flags only stop it *parsing* the
	// reasoning out, leaving the same tokens in the visible content.
	Reason string `json:"-"`
}

// MarshalJSON renders messages in the OpenAI wire format. A message with image
// attachments becomes a multimodal content-part array; everything else keeps
// the plain string content.
func (r ChatRequest) MarshalJSON() ([]byte, error) {
	type part struct {
		Type     string `json:"type"`
		Text     string `json:"text,omitempty"`
		ImageURL *struct {
			URL string `json:"url"`
		} `json:"image_url,omitempty"`
	}
	type wireMsg struct {
		Role       session.Role       `json:"role"`
		Content    any                `json:"content,omitempty"`
		ToolCalls  []session.ToolCall `json:"tool_calls,omitempty"`
		ToolCallID string             `json:"tool_call_id,omitempty"`
		Name       string             `json:"name,omitempty"`
	}
	msgs := make([]wireMsg, 0, len(r.Messages)+1)
	sawSystem := false
	for _, m := range r.Messages {
		w := wireMsg{Role: m.Role, ToolCalls: m.ToolCalls, ToolCallID: m.ToolCallID, Name: m.Name}
		// Append the reasoning switch to the system message. A system message
		// never carries images, so it can skip the multimodal branch below.
		if r.Reason != "" && m.Role == session.RoleSystem {
			sawSystem = true
			w.Content = strings.TrimSpace(m.Content + " " + r.Reason)
			msgs = append(msgs, w)
			continue
		}
		if len(m.Images) == 0 {
			if m.Content != "" {
				w.Content = m.Content
			}
		} else {
			parts := make([]part, 0, len(m.Images)+1)
			if m.Content != "" {
				parts = append(parts, part{Type: "text", Text: m.Content})
			}
			for _, img := range m.Images {
				p := part{Type: "image_url", ImageURL: &struct {
					URL string `json:"url"`
				}{URL: img.DataURL()}}
				parts = append(parts, p)
			}
			w.Content = parts
		}
		msgs = append(msgs, w)
	}
	// A request with no system message still needs the switch to reach the
	// model, so prepend one.
	if r.Reason != "" && !sawSystem {
		msgs = append([]wireMsg{{Role: session.RoleSystem, Content: r.Reason}}, msgs...)
	}
	// Streams only report token usage when asked to.
	type streamOpts struct {
		IncludeUsage bool `json:"include_usage"`
	}
	var so *streamOpts
	if r.Stream {
		so = &streamOpts{IncludeUsage: true}
	}
	return json.Marshal(struct {
		Model         string       `json:"model"`
		Messages      []wireMsg    `json:"messages"`
		Tools         []ToolSchema `json:"tools,omitempty"`
		Stream        bool         `json:"stream"`
		StreamOptions *streamOpts  `json:"stream_options,omitempty"`
	}{r.Model, msgs, r.Tools, r.Stream, so})
}

type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// Delta is one streamed increment.
type Delta struct {
	Content   string
	ToolCalls []ToolCallDelta
	// Reasoning is a thinking increment. Local Qwen3 models stream their
	// reasoning here (Ollama's OpenAI-compatible route uses "reasoning", and
	// some servers spell it "reasoning_content"), separately from the answer.
	Reasoning string
}

type ToolCallDelta struct {
	Index     int
	ID        string
	Name      string
	Arguments string
}

type StreamResult struct {
	Content   string
	ToolCalls []session.ToolCall
	Usage     *Usage
	// Cost is in USD, 0 when the backend does not report it.
	Cost float64
	// Reasoning is the full thinking text, for callers that want to record it.
	Reasoning string
}

type Client struct {
	BaseURL string
	APIKey  string
	HTTP    *http.Client
	// ExtraHeaders are merged into every request (e.g. OpenRouter rankings).
	ExtraHeaders map[string]string
	// Reason, when set, is stamped into each request's system message (see
	// ChatRequest.Reason). It carries the local provider's /no_think switch.
	Reason string
}

func NewClient(baseURL, apiKey string) *Client {
	if baseURL == "" {
		baseURL = "https://openrouter.ai/api/v1"
	}
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		APIKey:  apiKey,
		HTTP:    &http.Client{Timeout: 0}, // streaming: no overall timeout
	}
}

type chatChunk struct {
	Choices []struct {
		Delta struct {
			Content   string `json:"content"`
			Reasoning string `json:"reasoning"`
			// Some OpenAI-compatible servers use this spelling instead.
			ReasoningContent string `json:"reasoning_content"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *Usage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Code    any    `json:"code"`
	} `json:"error"`
}

// ChatStream performs a streaming completion and invokes onDelta for each
// increment. It returns the aggregated result when the stream ends.
func (c *Client) ChatStream(ctx context.Context, req ChatRequest, onDelta func(Delta)) (*StreamResult, error) {
	req.Stream = true
	// The client's switch wins only when the caller did not set one.
	if req.Reason == "" {
		req.Reason = c.Reason
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+c.APIKey)
	httpReq.Header.Set("Accept", "text/event-stream")
	for k, v := range c.ExtraHeaders {
		httpReq.Header.Set(k, v)
	}

	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		return nil, fmt.Errorf("provider: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}

	result := &StreamResult{}
	// Accumulate tool calls by index.
	type acc struct {
		id   string
		name string
		args strings.Builder
	}
	pending := map[int]*acc{}
	var order []int

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		var chunk chatChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue
		}
		if chunk.Error != nil {
			return nil, fmt.Errorf("provider: %s", chunk.Error.Message)
		}
		if chunk.Usage != nil {
			result.Usage = chunk.Usage
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		d := chunk.Choices[0].Delta
		if d.Content != "" {
			result.Content += d.Content
		}
		// Thinking arrives on its own field, before (and separately from) the
		// answer. Keep it out of Content so it never reaches the transcript as
		// prose.
		reasoning := d.Reasoning
		if reasoning == "" {
			reasoning = d.ReasoningContent
		}
		if reasoning != "" {
			result.Reasoning += reasoning
		}
		for _, tc := range d.ToolCalls {
			a := pending[tc.Index]
			if a == nil {
				a = &acc{}
				pending[tc.Index] = a
				order = append(order, tc.Index)
			}
			if tc.ID != "" {
				a.id = tc.ID
			}
			if tc.Function.Name != "" {
				a.name = tc.Function.Name
			}
			a.args.WriteString(tc.Function.Arguments)
		}
		if onDelta != nil {
			onDelta(Delta{
				Content: d.Content,
				// Thinking rides its own field so the UI can show it as a
				// collapsible block instead of mixing it into the answer.
				Reasoning: reasoning,
				ToolCalls: toDeltas(d.ToolCalls),
			})
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}

	for _, idx := range order {
		a := pending[idx]
		id := a.id
		if id == "" {
			id = fmt.Sprintf("call_%d_%d", time.Now().UnixNano(), idx)
		}
		result.ToolCalls = append(result.ToolCalls, session.ToolCall{
			ID:   id,
			Type: "function",
			Function: session.ToolCallFunc{
				Name:      a.name,
				Arguments: a.args.String(),
			},
		})
	}
	return result, nil
}

// Model describes one entry from the provider's model catalogue.
type Model struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	ContextLength int    `json:"context_length"`
}

// ListModels fetches the provider's model catalogue (OpenRouter's GET /models,
// which is public and needs no key).
func (c *Client) ListModels(ctx context.Context) ([]Model, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/models", nil)
	if err != nil {
		return nil, err
	}
	if c.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		return nil, fmt.Errorf("provider: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var body struct {
		Data []Model `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, err
	}
	return body.Data, nil
}

func toDeltas(in []struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}) []ToolCallDelta {
	out := make([]ToolCallDelta, 0, len(in))
	for _, tc := range in {
		out = append(out, ToolCallDelta{
			Index:     tc.Index,
			ID:        tc.ID,
			Name:      tc.Function.Name,
			Arguments: tc.Function.Arguments,
		})
	}
	return out
}
