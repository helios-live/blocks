package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/helios-live/blocks/core/internal/claudecode"
	"github.com/helios-live/blocks/core/internal/provider"
	"github.com/helios-live/blocks/core/internal/session"
	"github.com/helios-live/blocks/core/internal/tools"
)

// ToolCaller runs one tool call that arrived over MCP and returns its output.
type ToolCaller func(ctx context.Context, name, args string) (output string, isError bool)

// ToolHost serves an agent's tools to Claude Code for the length of one turn.
// The returned close func withdraws them.
type ToolHost interface {
	Open(schemas []provider.ToolSchema, call ToolCaller) (*claudecode.MCP, func())
}

const claudeToolNote = `

Your tools come from the "blocks" MCP server: read, edit, write, glob, grep, delete, bash, job, todo, ask_user and subagent are named mcp__blocks__<name>.`

// systemPrint fingerprints a system prompt.
func systemPrint(system string) string {
	h := sha256.Sum256([]byte(system))
	return hex.EncodeToString(h[:8])
}

// systemUpdate returns text to put ahead of the user's prompt when a resumed
// Claude Code conversation has not seen the current system prompt (it keeps
// the one it started with), and "" otherwise. A conversation recorded before
// fingerprints existed (empty print) gets the update once.
func systemUpdate(resumeID, seen, system string) string {
	if resumeID == "" || system == "" || seen == systemPrint(system) {
		return ""
	}
	return "<system-reminder>\nThe app's instructions changed since this conversation started. " +
		"They replace your earlier system prompt:\n\n" + system + "\n</system-reminder>"
}

// runClaude executes one user turn through Claude Code. Claude Code owns the
// model loop; every tool call comes back to runTool over MCP, so the governor,
// approvals and sandbox behave exactly as on the provider path.
func (a *Agent) runClaude(ctx context.Context, cc *claudecode.Runner, sess *session.Session, in session.Prompt, system string, emit Emit) error {
	if a.Host == nil {
		emit(Event{Type: "error", Text: "claude code: no tool host"})
		return fmt.Errorf("claude code: no tool host")
	}
	_, model, _ := a.cfg()

	// The loc provider: one tool, loc's JS context, and loc's own small
	// prompt plus the status-block guide (no blocks tool guidance, no house rules: that is where its
	// cost and speed come from). A script ends the task with finish(answer):
	// the answer is shown at once and Claude's turn just closes ("ok").
	schemas := a.toolSchemas()
	note := claudeToolNote
	marks := a.marks()
	if cc.Loc {
		js := tools.JSTool{Marks: marks}
		a.Tools.Add(js)
		schemas = a.locSchemas(js)
		p, err := tools.LocPrompt(a.Root())
		if err != nil {
			emit(Event{Type: "error", Text: err.Error()})
			return err
		}
		system, note = a.locSystem(p), ""
	}
	var finMu sync.Mutex
	var final *string
	finished := func() *string {
		finMu.Lock()
		defer finMu.Unlock()
		return final
	}

	// Approvals are answered one at a time, so tool calls run one at a time
	// even when Claude Code issues them in parallel.
	var toolMu sync.Mutex
	var n atomic.Int64
	mcp, closeTools := a.Host.Open(schemas, func(ctx context.Context, name, args string) (string, bool) {
		toolMu.Lock()
		defer toolMu.Unlock()
		call := session.ToolCall{
			ID:       fmt.Sprintf("cc_%d", n.Add(1)),
			Type:     "function",
			Function: session.ToolCallFunc{Name: name, Arguments: args},
		}
		if marks {
			sess.MarkRefs(markedIDs(args))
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
		if ans, ok := tools.SplitFinished(out); cc.Loc && ok {
			finMu.Lock()
			final = &ans
			finMu.Unlock()
			emit(Event{Type: "token", Text: ans})
			return "The answer was delivered to the user and the task is over. Reply with just: ok", false
		}
		if a.takeInterject() {
			out += a.interjectNote(emit)
		}
		if marks {
			out = sess.TagResult(out)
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

		finMu.Lock()
		final = nil
		finMu.Unlock()
		a.maybePrune(ctx, sess, emit)
		resumeID, upTo := sess.Claude()
		before := sess.SnapshotForModel()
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
		if gap, old := replay(before[upTo:]); gap != "" {
			prompt = gap + "\n\n" + prompt
			images = append(old, images...)
		}
		sysPrint := systemPrint(system + note)
		if upd := systemUpdate(resumeID, sess.ClaudeSystemPrint(), system+note); upd != "" {
			prompt = upd + "\n\n" + prompt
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
			System:   system + note,
			Prompt:   prompt,
			Images:   images,
			ResumeID: resumeID,
			MCP:      mcp,
		}, func(e claudecode.Event) {
			if finished() != nil && (e.Kind == "token" || e.Kind == "thinking") {
				return // the closing "ok" after finish()
			}
			switch e.Kind {
			case "token":
				emit(Event{Type: "token", Text: e.Text})
			case "thinking":
				emit(Event{Type: "reasoning", Text: e.Thinking})
			case "assistant":
				if e.Context > 0 {
					a.lastPrompt.Store(int64(e.Context))
				}
				if fin := finished(); fin != nil && len(e.ToolCalls) == 0 {
					// The closing "ok": the transcript keeps the answer
					// instead, once.
					if *fin == "" {
						return
					}
					e.Text, e.Thinking = *fin, ""
					empty := ""
					finMu.Lock()
					final = &empty
					finMu.Unlock()
				}
				for _, c := range e.ToolCalls {
					names[c.ID] = c.Function.Name
				}
				if pending != nil && pendingID == e.MessageID {
					pending.Content += e.Text
					pending.Reasoning += e.Thinking
					pending.ToolCalls = append(pending.ToolCalls, e.ToolCalls...)
					return
				}
				flush()
				pending = &session.Message{Role: session.RoleAssistant, Content: e.Text, Reasoning: e.Thinking, ToolCalls: e.ToolCalls}
				pendingID = e.MessageID
			case "usage":
				sess.TouchCache()
				emit(Event{Type: "usage", TokIn: e.In, TokOut: e.Out, TokRead: e.CacheRead, TokWrite: e.CacheWrite})
			case "result":
				cost := e.Cost
				if resumeID != "" {
					cost = 0 // the total includes turns this agent did not see
					if resumeID == a.costSID {
						cost = e.Cost - a.costSum
					}
				}
				a.costSID, a.costSum = e.SessionID, e.Cost
				if cost > 0 {
					emit(Event{Type: "usage", Cost: cost})
				}
			case "tool_results":
				flush()
				for _, r := range e.Results {
					sess.Append(session.Message{Role: session.RoleTool, ToolCallID: r.CallID, Name: names[r.CallID], Content: r.Content})
				}
				if fin := finished(); fin != nil && *fin != "" {
					// The user already sees the answer, but it only joins the
					// transcript with the closing message.
					sess.DraftText(*fin)
				}
				emit(Event{Type: "thinking"})
			}
		})
		flush()
		if fin := finished(); fin != nil && *fin != "" {
			// finish() but no closing message came: keep the answer anyway.
			sess.Append(session.Message{Role: session.RoleAssistant, Content: *fin})
		}
		if sid != "" {
			sess.SetClaude(sid)
			sess.SetClaudeSystemPrint(sysPrint)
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

// A replay is sent whole unless it would crowd the window; then calls and
// results are clipped. Only the newest replayImages images are sent again.
const (
	maxReplay    = 600_000 // bytes, about 150k tokens
	replayImages = 20
)

// replay renders turns Claude Code has not seen (taken on another provider,
// or before a prune started a new conversation) so it can pick up from there.
// It also returns the images to attach ahead of the prompt's own.
func replay(msgs []session.Message) (string, []session.Image) {
	s, images := replayText(msgs, 0, 0)
	if len(s) > maxReplay {
		s, images = replayText(msgs, 500, 2000)
	}
	return s, images
}

// replayText clips call arguments and results to the given sizes, 0 for whole.
func replayText(msgs []session.Message, maxArgs, maxResult int) (string, []session.Image) {
	cut := func(s string, n int) string {
		if n == 0 {
			return s
		}
		return clip(s, n)
	}
	total := 0
	for _, m := range msgs {
		total += len(m.Images)
	}
	skip := max(0, total-replayImages)
	var images []session.Image
	var b strings.Builder
	for _, m := range msgs {
		switch m.Role {
		case session.RoleUser:
			fmt.Fprintf(&b, "User: %s\n\n", m.Content)
			for _, img := range m.Images {
				if skip > 0 {
					skip--
					b.WriteString("(User attached an image, not shown here.)\n\n")
					continue
				}
				images = append(images, img)
				fmt.Fprintf(&b, "(User attached an image: number %d of the images in this message.)\n\n", len(images))
			}
		case session.RoleAssistant:
			if strings.TrimSpace(m.Content) != "" {
				fmt.Fprintf(&b, "Assistant: %s\n\n", m.Content)
			}
			for _, c := range m.ToolCalls {
				fmt.Fprintf(&b, "Assistant called %s %s\n\n", c.Function.Name, cut(c.Function.Arguments, maxArgs))
			}
		case session.RoleTool:
			fmt.Fprintf(&b, "Result of %s: %s\n\n", m.Name, cut(m.Content, maxResult))
		}
	}
	if b.Len() == 0 {
		return "", nil
	}
	return "<earlier_conversation>\n" + strings.TrimSpace(b.String()) + "\n</earlier_conversation>", images
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
