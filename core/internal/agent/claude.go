package agent

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/alex/blocks/core/internal/claudecode"
	"github.com/alex/blocks/core/internal/provider"
	"github.com/alex/blocks/core/internal/session"
	"github.com/alex/blocks/core/internal/tools"
)

// ToolCaller runs one tool call that arrived over MCP and returns its output.
type ToolCaller func(ctx context.Context, name, args string) (output string, isError bool)

// ToolHost serves an agent's tools to Claude Code for the length of one turn.
// The returned close func withdraws them.
type ToolHost interface {
	Open(schemas []provider.ToolSchema, call ToolCaller) (*claudecode.MCP, func())
}

const claudeToolNote = `

Your tools come from the "blocks" MCP server: read, edit, write, glob, grep, delete, bash, job, todo and subagent are named mcp__blocks__<name>.`

// runClaude executes one user turn through Claude Code. Claude Code owns the
// model loop; every tool call comes back to runTool over MCP, so the governor,
// approvals and sandbox behave exactly as on the provider path.
func (a *Agent) runClaude(ctx context.Context, cc *claudecode.Runner, sess *session.Session, in session.Prompt, system string, emit Emit) error {
	if a.Host == nil {
		emit(Event{Type: "error", Text: "claude code: no tool host"})
		return fmt.Errorf("claude code: no tool host")
	}
	_, model, _ := a.cfg()

	// Approvals are answered one at a time, so tool calls run one at a time
	// even when Claude Code issues them in parallel.
	var toolMu sync.Mutex
	var n atomic.Int64
	mcp, closeTools := a.Host.Open(a.toolSchemas(), func(ctx context.Context, name, args string) (string, bool) {
		toolMu.Lock()
		defer toolMu.Unlock()
		call := session.ToolCall{
			ID:       fmt.Sprintf("cc_%d", n.Add(1)),
			Type:     "function",
			Function: session.ToolCallFunc{Name: name, Arguments: args},
		}
		var res tools.Result
		if a.interjected() {
			res = a.skipTool(call, emit)
		} else {
			res = a.runTool(ctx, sess, call, emit)
		}
		// Claude Code owns the loop, so a "send now" reaches the model by
		// riding along in this tool result.
		out := res.Output
		if a.takeInterject() {
			out += a.interjectNote(emit)
		}
		return out, res.Error
	})
	defer closeTools()

	inputs := []session.Prompt{in}
	for {
		if ctx.Err() != nil {
			emit(Event{Type: "error", Text: "cancelled"})
			return ctx.Err()
		}

		resumeID, upTo := sess.Claude()
		before := sess.Snapshot()
		if upTo > len(before) {
			upTo = len(before)
		}
		var texts []string
		var images []session.Image
		for _, p := range inputs {
			if strings.TrimSpace(p.Text) != "" {
				texts = append(texts, p.Text)
			}
			images = append(images, p.Images...)
		}
		prompt := strings.Join(texts, "\n\n")
		if gap := replay(before[upTo:]); gap != "" {
			prompt = gap + "\n\n" + prompt
		}
		for _, p := range inputs {
			sess.Append(session.Message{Role: session.RoleUser, Content: p.Text, Images: p.Images})
		}

		// Claude Code reports each assistant message once per content block;
		// blocks keeps them merged so the transcript stays valid for the
		// provider path too.
		var pending *session.Message
		pendingID := ""
		names := map[string]string{}
		flush := func() {
			if pending != nil {
				sess.Append(*pending)
				pending = nil
			}
		}

		emit(Event{Type: "thinking"})
		sid, err := cc.Turn(ctx, claudecode.TurnRequest{
			Cwd:      a.Root(),
			Model:    model,
			System:   system + claudeToolNote,
			Prompt:   prompt,
			Images:   images,
			ResumeID: resumeID,
			MCP:      mcp,
		}, func(e claudecode.Event) {
			switch e.Kind {
			case "token":
				emit(Event{Type: "token", Text: e.Text})
			case "assistant":
				for _, c := range e.ToolCalls {
					names[c.ID] = c.Function.Name
				}
				if pending != nil && pendingID == e.MessageID {
					pending.Content += e.Text
					pending.ToolCalls = append(pending.ToolCalls, e.ToolCalls...)
					return
				}
				flush()
				pending = &session.Message{Role: session.RoleAssistant, Content: e.Text, ToolCalls: e.ToolCalls}
				pendingID = e.MessageID
			case "tool_results":
				flush()
				for _, r := range e.Results {
					sess.Append(session.Message{Role: session.RoleTool, ToolCallID: r.CallID, Name: names[r.CallID], Content: r.Content})
				}
				emit(Event{Type: "thinking"})
			}
		})
		flush()
		if sid != "" {
			sess.SetClaude(sid)
		}
		if err != nil {
			if ctx.Err() != nil {
				emit(Event{Type: "error", Text: "cancelled"})
				return ctx.Err()
			}
			emit(Event{Type: "error", Text: err.Error()})
			return err
		}

		inputs = inputs[:0]
		if a.DrainQueue != nil {
			for _, p := range a.DrainQueue() {
				if p.Empty() {
					continue
				}
				emit(Event{Type: "user", Text: p.Text, Images: p.Images})
				inputs = append(inputs, p)
			}
		}
		if len(inputs) == 0 {
			emit(Event{Type: "done"})
			return nil
		}
	}
}

// replay renders turns Claude Code has not seen (taken on another provider,
// or before the session switched) so it can pick up the conversation.
func replay(msgs []session.Message) string {
	var b strings.Builder
	for _, m := range msgs {
		switch m.Role {
		case session.RoleUser:
			fmt.Fprintf(&b, "User: %s\n\n", m.Content)
			if n := len(m.Images); n > 0 {
				fmt.Fprintf(&b, "(User attached %d image(s), not shown here.)\n\n", n)
			}
		case session.RoleAssistant:
			if strings.TrimSpace(m.Content) != "" {
				fmt.Fprintf(&b, "Assistant: %s\n\n", m.Content)
			}
			for _, c := range m.ToolCalls {
				fmt.Fprintf(&b, "Assistant called %s %s\n\n", c.Function.Name, clip(c.Function.Arguments, 500))
			}
		case session.RoleTool:
			fmt.Fprintf(&b, "Result of %s: %s\n\n", m.Name, clip(m.Content, 2000))
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return "<earlier_conversation>\n" + strings.TrimSpace(b.String()) + "\n</earlier_conversation>"
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
