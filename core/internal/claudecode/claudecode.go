// Package claudecode drives the Claude Code CLI in headless mode, so blocks can
// run on a Claude subscription instead of an OpenRouter key. Claude Code owns
// the model loop; blocks' own tools are handed to it over MCP (see
// server/mcp.go), so the governor, approvals and sandbox still apply.
package claudecode

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/helios-live/blocks/core/internal/provider"
	"github.com/helios-live/blocks/core/internal/session"
)

// ToolPrefix is how Claude Code names tools served by the "blocks" MCP server.
const ToolPrefix = "mcp__blocks__"

// Default models, as Claude Code aliases.
const (
	DefaultChatModel  = "sonnet"
	DefaultJudgeModel = "haiku"
)

// Models is the catalogue offered in Settings. Claude Code resolves the
// aliases to the current model of each family.
var Models = []provider.Model{
	{ID: "opus", Name: "Claude Opus"},
	{ID: "sonnet", Name: "Claude Sonnet"},
	{ID: "haiku", Name: "Claude Haiku"},
}

// Runner spawns the CLI. Token is a long-lived subscription token from
// `claude setup-token`; empty falls back to the CLI's own login.
type Runner struct {
	Bin   string
	Token string
	// Loc runs the turn as loc's tool mode: the model's only tool is loc's
	// persistent JS context (tools.JSTool) and its system prompt is loc's
	// small one, not blocks' own (the "loc" provider).
	Loc bool
}

// MCP points Claude Code at the blocks tool server for one turn.
type MCP struct {
	URL   string
	Token string
}

// TurnRequest is one user turn.
type TurnRequest struct {
	Cwd    string
	Model  string
	System string
	Prompt string
	// Images are sent alongside Prompt as image content blocks.
	Images   []session.Image
	ResumeID string
	MCP      *MCP
}

// Event is one decoded line of Claude Code's stream-json output, reduced to
// what blocks needs.
type Event struct {
	// Kind: session | token | thinking | assistant | usage | tool_results | result
	Kind string
	Text string
	// Thinking is the model's reasoning: streamed incrementally on a
	// "thinking" event, and carried whole on the "assistant" event's thinking
	// blocks so the transcript can keep it.
	Thinking string

	// assistant
	MessageID string
	ToolCalls []session.ToolCall

	// tool_results
	Results []ToolResult

	// Context is the prompt size of the API call behind an assistant
	// event (input + cache read + cache write tokens), 0 when unreported.
	Context int

	// usage: one API call's prompt tokens (cache included) and output tokens
	In, Out int
	// the part of In read from and written to the prompt cache
	CacheRead, CacheWrite int

	// result
	SessionID string
	IsError   bool
	// Cost is what the whole run would cost at API prices, in USD.
	Cost float64
}

type ToolResult struct {
	CallID  string
	Content string
	IsError bool
}

func (r *Runner) bin() string {
	if r.Bin != "" {
		return r.Bin
	}
	return findClaude()
}

// findClaude locates the CLI. An app opened from Finder gets a bare PATH
// without ~/.local/bin or Homebrew, so the usual install spots are checked too.
func findClaude() string {
	if p, err := exec.LookPath("claude"); err == nil {
		return p
	}
	home, _ := os.UserHomeDir()
	for _, p := range []string{
		filepath.Join(home, ".local", "bin", "claude"),
		filepath.Join(home, ".claude", "local", "claude"),
		"/opt/homebrew/bin/claude",
		"/usr/local/bin/claude",
	} {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	return "claude"
}

// env makes sure the CLI bills the subscription: an API key in the
// environment would win over the OAuth token.
func (r *Runner) env() []string {
	out := make([]string, 0, len(os.Environ())+3)
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT":
			continue
		case "CLAUDE_CODE_OAUTH_TOKEN":
			if r.Token != "" {
				continue
			}
		}
		out = append(out, kv)
	}
	if r.Token != "" {
		out = append(out, "CLAUDE_CODE_OAUTH_TOKEN="+r.Token)
	}
	// Tool calls can wait on a human approval for a long time.
	out = append(out, "MCP_TOOL_TIMEOUT=86400000")
	return out
}

// baseArgs isolates the CLI from the user's own Claude Code setup (hooks,
// plugins, CLAUDE.md, slash commands) so blocks behaves the same everywhere.
func baseArgs(model, system string) []string {
	args := []string{
		"-p",
		"--output-format", "stream-json",
		"--verbose",
		"--setting-sources", "",
		"--disable-slash-commands",
		"--strict-mcp-config",
		"--tools", "",
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	if system != "" {
		args = append(args, "--system-prompt", system)
	}
	return args
}

// Turn runs one prompt to completion, streaming events. It returns the Claude
// Code session id so the next turn can resume the same conversation.
func (r *Runner) Turn(ctx context.Context, req TurnRequest, onEvent func(Event)) (string, error) {
	args := append(baseArgs(req.Model, req.System), "--include-partial-messages")
	if req.ResumeID != "" {
		args = append(args, "--resume", req.ResumeID)
	}
	if req.MCP != nil {
		cfg, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{
			"blocks": map[string]any{
				"type":    "http",
				"url":     req.MCP.URL,
				"headers": map[string]string{"Authorization": "Bearer " + req.MCP.Token},
			},
		}})
		args = append(args, "--mcp-config", string(cfg), "--allowedTools", "mcp__blocks")
	}

	stdin := req.Prompt
	if len(req.Images) > 0 {
		// Plain-text stdin cannot carry images, so send the turn as a single
		// stream-json user message with image content blocks.
		in, err := userMessageJSON(req.Prompt, req.Images)
		if err != nil {
			return "", err
		}
		args = append(args, "--input-format", "stream-json")
		stdin = in
	}

	cmd := exec.CommandContext(ctx, r.bin(), args...)
	cmd.Dir = req.Cwd
	cmd.Env = r.env()
	cmd.Stdin = strings.NewReader(stdin)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("claude code: %w", err)
	}

	sid, res, perr := parse(out, onEvent)
	werr := cmd.Wait()
	if ctx.Err() != nil {
		return sid, ctx.Err()
	}
	if perr != nil {
		return sid, perr
	}
	if res == nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" && werr != nil {
			msg = werr.Error()
		}
		return sid, fmt.Errorf("claude code: no result: %s", msg)
	}
	if res.IsError {
		return sid, fmt.Errorf("claude code: %s", res.Text)
	}
	return sid, nil
}

// userMessageJSON renders one stream-json input line: a user message with a
// text block followed by base64 image blocks.
func userMessageJSON(text string, images []session.Image) (string, error) {
	content := make([]map[string]any, 0, len(images)+1)
	if strings.TrimSpace(text) != "" {
		content = append(content, map[string]any{"type": "text", "text": text})
	}
	for _, img := range images {
		content = append(content, map[string]any{
			"type": "image",
			"source": map[string]string{
				"type":       "base64",
				"media_type": img.MediaType,
				"data":       img.Data,
			},
		})
	}
	b, err := json.Marshal(map[string]any{
		"type":    "user",
		"message": map[string]any{"role": "user", "content": content},
	})
	if err != nil {
		return "", err
	}
	return string(b) + "\n", nil
}

// ChatStream answers a tool-less request (the safety judge) through the CLI,
// so the judge runs on the subscription too. It matches provider.Client's
// signature so it can stand in for it.
func (r *Runner) ChatStream(ctx context.Context, req provider.ChatRequest, onDelta func(provider.Delta)) (*provider.StreamResult, error) {
	var system, prompt strings.Builder
	for _, m := range req.Messages {
		if m.Role == session.RoleSystem {
			system.WriteString(m.Content)
			continue
		}
		prompt.WriteString(m.Content)
		prompt.WriteString("\n\n")
	}
	cmd := exec.CommandContext(ctx, r.bin(), append(baseArgs(req.Model, system.String()), "--no-session-persistence")...)
	cmd.Dir = os.TempDir()
	cmd.Env = r.env()
	cmd.Stdin = strings.NewReader(prompt.String())
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("claude code: %w", err)
	}
	_, res, perr := parse(out, nil)
	_ = cmd.Wait()
	if perr != nil {
		return nil, perr
	}
	if res == nil {
		return nil, fmt.Errorf("claude code: no result")
	}
	if res.IsError {
		return nil, fmt.Errorf("claude code: %s", res.Text)
	}
	if onDelta != nil {
		onDelta(provider.Delta{Content: res.Text})
	}
	return &provider.StreamResult{Content: res.Text, Cost: res.Cost,
		Usage: &provider.Usage{PromptTokens: res.In, CompletionTokens: res.Out}}, nil
}

// line is the subset of stream-json fields blocks reads.
type line struct {
	Type      string    `json:"type"`
	Subtype   string    `json:"subtype"`
	SessionID string    `json:"session_id"`
	IsError   bool      `json:"is_error"`
	Result    string    `json:"result"`
	Cost      float64   `json:"total_cost_usd"`
	Usage     *tokUsage `json:"usage"` // on the result line, the whole run's
	Event     *struct {
		Type  string `json:"type"`
		Delta struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Thinking string `json:"thinking"`
		} `json:"delta"`
		// message_start carries the prompt usage, message_delta the final
		// output count.
		Message *struct {
			Usage *tokUsage `json:"usage"`
		} `json:"message"`
		Usage *tokUsage `json:"usage"`
	} `json:"event"`
	Message *struct {
		ID      string    `json:"id"`
		Content []block   `json:"content"`
		Usage   *tokUsage `json:"usage"`
	} `json:"message"`
}

type tokUsage struct {
	In         int `json:"input_tokens"`
	CacheRead  int `json:"cache_read_input_tokens"`
	CacheWrite int `json:"cache_creation_input_tokens"`
	Out        int `json:"output_tokens"`
}

type block struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

func parse(r io.Reader, onEvent func(Event)) (string, *Event, error) {
	emit := func(e Event) {
		if onEvent != nil {
			onEvent(e)
		}
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1024*1024), 64*1024*1024)
	sid := ""
	var res *Event
	var call tokUsage // prompt tokens of the API call being streamed
	for sc.Scan() {
		var l line
		if json.Unmarshal(sc.Bytes(), &l) != nil {
			continue
		}
		if l.SessionID != "" && l.SessionID != sid {
			sid = l.SessionID
			emit(Event{Kind: "session", SessionID: sid})
		}
		switch l.Type {
		case "stream_event":
			if l.Event == nil {
				continue
			}
			switch {
			case l.Event.Type == "message_start":
				call = tokUsage{}
				if m := l.Event.Message; m != nil && m.Usage != nil {
					call = *m.Usage
				}
			case l.Event.Type == "message_delta" && l.Event.Usage != nil:
				emit(Event{Kind: "usage", In: call.In + call.CacheRead + call.CacheWrite, Out: l.Event.Usage.Out,
					CacheRead: call.CacheRead, CacheWrite: call.CacheWrite})
				call = tokUsage{}
			case l.Event.Type == "content_block_delta" && l.Event.Delta.Type == "text_delta":
				emit(Event{Kind: "token", Text: l.Event.Delta.Text})
			case l.Event.Type == "content_block_delta" && l.Event.Delta.Type == "thinking_delta":
				// Extended thinking streams on its own delta type, before the
				// answer. Forward it separately so the UI can show it as a
				// collapsible block rather than as prose.
				// Some models stream thinking with no readable text (omitted or
				// redacted, signature only); an empty delta would open an empty
				// "Thinking" block in the UI, so it is dropped here.
				if l.Event.Delta.Thinking != "" {
					emit(Event{Kind: "thinking", Thinking: l.Event.Delta.Thinking})
				}
			}
		case "assistant":
			if l.Message == nil {
				continue
			}
			ev := Event{Kind: "assistant", MessageID: l.Message.ID}
			if u := l.Message.Usage; u != nil {
				ev.Context = u.In + u.CacheRead + u.CacheWrite
			}
			for _, b := range l.Message.Content {
				switch b.Type {
				case "text":
					ev.Text += b.Text
				case "thinking":
					ev.Thinking += b.Thinking
				case "tool_use":
					args := string(b.Input)
					if args == "" {
						args = "{}"
					}
					ev.ToolCalls = append(ev.ToolCalls, session.ToolCall{
						ID: b.ID, Type: "function",
						Function: session.ToolCallFunc{Name: strings.TrimPrefix(b.Name, ToolPrefix), Arguments: args},
					})
				}
			}
			emit(ev)
		case "user":
			if l.Message == nil {
				continue
			}
			ev := Event{Kind: "tool_results"}
			for _, b := range l.Message.Content {
				if b.Type == "tool_result" {
					ev.Results = append(ev.Results, ToolResult{CallID: b.ToolUseID, Content: resultText(b.Content), IsError: b.IsError})
				}
			}
			if len(ev.Results) > 0 {
				emit(ev)
			}
		case "result":
			res = &Event{Kind: "result", Text: l.Result, SessionID: l.SessionID, IsError: l.IsError, Cost: l.Cost}
			if u := l.Usage; u != nil {
				res.In, res.Out = u.In+u.CacheRead+u.CacheWrite, u.Out
			}
			emit(*res)
		}
	}
	return sid, res, sc.Err()
}

// resultText flattens a tool_result content field, which is either a string
// or a list of text blocks.
func resultText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []block
	if json.Unmarshal(raw, &blocks) == nil {
		var b strings.Builder
		for _, x := range blocks {
			b.WriteString(x.Text)
		}
		return b.String()
	}
	return string(raw)
}
