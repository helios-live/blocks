// Package agent implements the core loop: prompt -> model -> tool calls ->
// governor -> tool results -> model -> ... until a final answer.
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/alex/blocks/core/internal/claudecode"
	"github.com/alex/blocks/core/internal/governor"
	"github.com/alex/blocks/core/internal/orchestrator"
	"github.com/alex/blocks/core/internal/provider"
	"github.com/alex/blocks/core/internal/session"
	"github.com/alex/blocks/core/internal/tools"
)

type Event struct {
	Type      string `json:"type"` // token | thinking | tool_call | tool_output | tool_result | permission_request | audit | error | done
	SessionID string `json:"session_id,omitempty"`
	Text      string `json:"text,omitempty"`
	Tool      string `json:"tool,omitempty"`
	Args      string `json:"args,omitempty"`
	CallID    string `json:"call_id,omitempty"`
	OK        bool   `json:"ok,omitempty"`
	Verdict   string `json:"verdict,omitempty"`
	Layer     string `json:"layer,omitempty"`
	Reason    string `json:"reason,omitempty"`
	Risk      string `json:"risk,omitempty"`
	// Outside is set on permission_request when the action reaches outside the
	// project root, so the UI can offer a session grant.
	Outside bool `json:"outside,omitempty"`
	// OutsideScope names the capability the "allow for session" button would
	// grant ("read_outside" | "write_outside" | "exec_outside"), so the UI can
	// label the button for what it actually unlocks.
	OutsideScope string `json:"outside_scope,omitempty"`
	// Diff carries the line diff of an edit: the preview on a
	// permission_request, and the applied change on a tool_result.
	Diff []tools.DiffLine `json:"diff,omitempty"`
	// DurationMS is how long the tool ran, on a tool_result event.
	DurationMS float64 `json:"duration_ms,omitempty"`
	// Todos carries the session task list on a "todos" event.
	Todos []session.Todo `json:"todos,omitempty"`
	// Subagents carries the orchestrator board on a "subagents" event, grouped
	// into the current / paused / done sections the command bridge renders.
	Subagents *orchestrator.Snapshot `json:"subagents,omitempty"`
	// Images carries a user message's attachments on "user"/"queued" events.
	Images []session.Image `json:"images,omitempty"`
}

type Emit func(Event)

// PermitRequest is sent to the UI when human approval is required.
type PermitRequest struct {
	ID        string `json:"id"`
	Tool      string `json:"tool"`
	Args      string `json:"args"`
	Reason    string `json:"reason"`
	Risk      string `json:"risk"`
	MemoryKey string `json:"memory_key"`
}

type PermitResponse struct {
	Allow    bool `json:"allow"`
	Remember bool `json:"remember"`
	// Scope grants a broader session capability instead of a one-off approval.
	// Currently only "read_outside" (read-only tools outside the project root).
	Scope string `json:"scope,omitempty"`
}

// PermissionBroker bridges escalations to the UI.
type PermissionBroker interface {
	Request(ctx context.Context, req PermitRequest) (PermitResponse, error)
}

type Agent struct {
	Provider *provider.Client
	Model    string
	System   string
	Tools    *tools.Registry
	Governor *governor.Governor
	MaxSteps int

	// mu guards the configurable fields below so the settings UI can swap the
	// model or judge while a turn is in flight without racing its reads.
	mu       sync.Mutex
	provider *provider.Client
	model    string
	governor *governor.Governor
	// claude, when set, runs turns through Claude Code on the subscription
	// instead of provider.
	claude *claudecode.Runner

	// Host serves this agent's tools to Claude Code over MCP.
	Host ToolHost

	broker PermissionBroker

	// NoEscalation, when true, stops this agent asking the user for approval.
	// Subagents run inside the orchestrator's turn, so blocking on a prompt
	// would deadlock the whole turn (the UI cannot answer while the turn that
	// spawned them is still running). Instead an "ask" verdict is refused and
	// reported back to the model, which can adapt or do the work itself.
	NoEscalation bool

	// Subs is the session's orchestrator board. The agent only reads it, to
	// surface a "subagents" event whenever the subagent tool changes it; the
	// tool itself performs the writes.
	Subs SubagentReader

	// DrainQueue, when set, is called at the start of each round to pull any
	// user messages that arrived while the turn was running. All of them are
	// appended as user messages together, so the very next model call sees the
	// whole batch without the agent having to stop and restart.
	DrainQueue func() []session.Prompt
	// Requeue puts a prompt back on the queue (used when an interjection
	// cannot carry it mid-turn, e.g. images on the Claude Code path).
	Requeue func(session.Prompt)

	// Jobs holds this session's background shell commands. Nil disables
	// backgrounding (subagents), so their commands always run to completion.
	Jobs *tools.Jobs
	// inter tracks a "send now" from the user; see interject.go.
	inter interjection
}

// SetBroker wires the UI escalation channel.
func (a *Agent) SetBroker(b PermissionBroker) { a.broker = b }

// SubagentReader is the read side of the orchestrator board. The agent needs it
// only to snapshot the board when the subagent tool mutates it.
type SubagentReader interface {
	Snapshot() orchestrator.Snapshot
}

// SetSubagents wires the orchestrator board so subagent edits reach the UI.
func (a *Agent) SetSubagents(s SubagentReader) { a.Subs = s }

// Configure atomically rebinds the provider, chat model and governor. Safe to
// call between steps of a running turn.
func (a *Agent) Configure(c *provider.Client, model string, gov *governor.Governor) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.provider = c
	a.model = model
	a.governor = gov
}

// SetClaude switches the agent to Claude Code (nil switches back to provider).
func (a *Agent) SetClaude(r *claudecode.Runner) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.claude = r
}

// Claude reports the Claude Code runner, or nil when provider is in use.
func (a *Agent) Claude() *claudecode.Runner {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.claude
}

func (a *Agent) cfg() (*provider.Client, string, *governor.Governor) {
	a.mu.Lock()
	defer a.mu.Unlock()
	gov := a.governor
	if gov == nil {
		gov = a.Governor
	}
	return a.provider, a.model, gov
}

// Current reports the active provider, chat model and governor.
func (a *Agent) Current() (*provider.Client, string, *governor.Governor) { return a.cfg() }

const defaultSystem = `You are blocks, a coding agent embedded in a desktop app.
You help with software engineering tasks in the user's chosen project folder.

Use the provided tools to inspect and modify files. Prefer reading before editing.
Keep responses concise. When you are done, give a short summary of what you changed.

File work goes through the dedicated tools, never the shell:
- Use "read" to read a file, with offset/limit for specific lines.
- Use "edit" to replace text in place (old_string/new_string).
- Use "write" to create or overwrite a file.
Do not shell out to sed, awk, or inline scripting one-liners (python/perl/ruby/node)
to read lines or rewrite file contents; those calls are refused by policy.

By default, start with the todo tool whenever the work will take more than about
10 seconds: anything needing more than one or two tool calls, any edit, build, test
run, or multi-file search. Publish the list before doing the work, send the full list
on each call, keep exactly one item in_progress, and mark items completed as you
finish them. Skip it only for instant answers, such as a single read or a question
you can answer directly.

All file paths are relative to the project root. Some tool calls require approval;
if one is denied, adapt and continue or explain why you are blocked.`

// Run executes the loop for one user turn. It blocks until the turn completes.
func (a *Agent) Run(ctx context.Context, sess *session.Session, userText string, emit Emit) error {
	return a.RunPrompt(ctx, sess, session.Prompt{Text: userText}, emit)
}

// RunPrompt is Run for a prompt that may carry image attachments.
func (a *Agent) RunPrompt(ctx context.Context, sess *session.Session, in session.Prompt, emit Emit) error {
	if a.MaxSteps <= 0 {
		a.MaxSteps = 40
	}
	system := a.System
	if system == "" {
		system = defaultSystem
	}
	// A fresh run starts with the queue drained, so any earlier "send now"
	// has been honoured.
	a.takeInterject()
	if cc := a.Claude(); cc != nil {
		return a.runClaude(ctx, cc, sess, in, system, emit)
	}
	sess.Append(session.Message{Role: session.RoleUser, Content: in.Text, Images: in.Images})

	toolSchemas := a.toolSchemas()

	for step := 0; step < a.MaxSteps; step++ {
		if ctx.Err() != nil {
			emit(Event{Type: "error", Text: "cancelled"})
			return ctx.Err()
		}

		// Fold in anything the user queued while the previous round was running.
		// All pending messages join the transcript now, so this round's model
		// call sees them together. This also honours a "send now".
		a.takeInterject()
		a.drainQueue(sess, emit)

		msgs := append([]session.Message{{Role: session.RoleSystem, Content: system}}, sess.Snapshot()...)
		emit(Event{Type: "thinking"})
		client, model, _ := a.cfg()
		result, err := client.ChatStream(ctx, provider.ChatRequest{
			Model:    model,
			Messages: msgs,
			Tools:    toolSchemas,
		}, func(d provider.Delta) {
			if d.Content != "" {
				emit(Event{Type: "token", Text: d.Content})
			}
		})
		if err != nil {
			emit(Event{Type: "error", Text: err.Error()})
			return err
		}

		sess.Append(session.Message{
			Role:      session.RoleAssistant,
			Content:   result.Content,
			ToolCalls: result.ToolCalls,
		})

		if len(result.ToolCalls) == 0 {
			// If the user queued more input while we were writing, keep going:
			// the next round folds those messages in instead of ending the turn.
			if n := a.drainQueue(sess, emit); n > 0 {
				continue
			}
			emit(Event{Type: "done"})
			return nil
		}

		for _, call := range result.ToolCalls {
			// After a "send now", the remaining calls are skipped so the
			// user's message reaches the model next round.
			var res tools.Result
			if a.interjected() {
				res = a.skipTool(call, emit)
			} else {
				res = a.runTool(ctx, sess, call, emit)
			}
			sess.Append(session.Message{
				Role:       session.RoleTool,
				ToolCallID: call.ID,
				Name:       call.Function.Name,
				Content:    res.Output,
				DurationMS: durationMS(res.Duration),
			})
		}
	}
	emit(Event{Type: "error", Text: "reached max steps"})
	return fmt.Errorf("max steps exceeded")
}

// timedRun runs the tool and records how long the run itself took. Time spent
// judging or waiting for the user's approval is deliberately excluded.
func timedRun(ctx context.Context, tool tools.Tool, root, args string) tools.Result {
	start := time.Now()
	res := tool.Run(ctx, root, json.RawMessage(args))
	res.Duration = time.Since(start)
	return res
}

// durationMS renders a duration as fractional milliseconds (µs precision), so
// sub-millisecond tools still report a non-zero time.
func durationMS(d time.Duration) float64 {
	return float64(d.Microseconds()) / 1000
}

func (a *Agent) runTool(ctx context.Context, sess *session.Session, call session.ToolCall, emit Emit) tools.Result {
	tool, ok := a.Tools.Get(call.Function.Name)
	if !ok {
		res := tools.Result{Output: "unknown tool " + call.Function.Name, Error: true}
		emit(Event{Type: "tool_result", Tool: call.Function.Name, CallID: call.ID, OK: false, Text: res.Output})
		return res
	}

	emit(Event{Type: "tool_call", Tool: call.Function.Name, Args: call.Function.Arguments, CallID: call.ID})

	summary := lastUserSummary(sess)
	_, _, gov := a.cfg()
	dec := gov.Evaluate(ctx, sess, call, summary)
	sess.Audit_log(session.PermissionDecision{
		Tool: call.Function.Name, Args: call.Function.Arguments, CallID: call.ID,
		Verdict: string(dec.Verdict), Layer: dec.Layer, Reason: dec.Reason,
	})
	emit(Event{
		Type: "audit", Tool: call.Function.Name, CallID: call.ID,
		Verdict: string(dec.Verdict), Layer: dec.Layer, Reason: dec.Reason, Risk: dec.Risk,
	})

	var res tools.Result
	// approvedOnce carries the access bits unlocked by a one-off "allow once"
	// answer, so it applies to this call only and is not persisted.
	var approvedOnce tools.Access
	// Approved outside access relaxes the tools' path sandbox so the call
	// actually reaches the target. The bits are derived from the session
	// capabilities the user granted, and they match the tool's operation: a
	// read grant never lifts the write sandbox, and vice versa.
	// live streams a running command's output to the UI as it is produced.
	live := func(c context.Context) context.Context {
		return tools.WithOutput(a.toolContext(c), func(chunk string) {
			emit(Event{Type: "tool_output", Tool: call.Function.Name, CallID: call.ID, Text: chunk})
		})
	}
	runCtx := live(a.accessContext(ctx, sess, call, approvedOnce))
	switch dec.Verdict {
	case governor.Deny:
		res = deniedResult(dec.Reason, dec.Layer)
	case governor.Ask:
		// A "send now" while waiting for approval withdraws the request: the
		// user chose to talk instead of answering it.
		actx, stopAsk := a.untilInterject(ctx)
		resp, err := a.askUser(actx, sess, call, dec, emit)
		stopAsk()
		switch {
		case err != nil && ctx.Err() == nil && a.interjected():
			res = tools.Result{Output: "Not run: the user sent a new message instead of answering the approval prompt for this call. Read it first, then decide whether this call is still needed.", Error: true}
		case err != nil:
			res = tools.Result{Output: "permission error: " + err.Error(), Error: true}
		case !resp.Allow:
			res = deniedResult(dec.Reason, "user")
			// Surface the human decision distinctly from the judge's "ask".
			sess.Audit_log(session.PermissionDecision{
				Tool: call.Function.Name, Args: call.Function.Arguments, CallID: call.ID,
				Verdict: "deny", Layer: "user", Reason: "denied in the app",
			})
			emit(Event{
				Type: "audit", Tool: call.Function.Name, CallID: call.ID,
				Verdict: "deny", Layer: "user", Reason: "denied in the app",
			})
		default:
			// A session-scope grant records a capability; otherwise the
			// approval is one-off. Either way the approved call runs now with
			// the access its approval unlocked.
			switch resp.Scope {
			case governor.CapReadOutside, governor.CapWriteOutside, governor.CapExecOutside:
				sess.AllowCapability(resp.Scope)
			default:
				approvedOnce = a.neededAccess(call)
				if resp.Remember {
					sess.Allow(session.MemoryKey(call.Function.Name, call.Function.Arguments))
				}
			}
			runCtx = live(a.accessContext(ctx, sess, call, approvedOnce))
			res = timedRun(runCtx, tool, a.Root(), call.Function.Arguments)
		}
	default:
		res = timedRun(runCtx, tool, a.Root(), call.Function.Arguments)
	}

	emit(Event{Type: "tool_result", Tool: call.Function.Name, CallID: call.ID, OK: !res.Error, Text: res.Output, Diff: res.Diff,
		DurationMS: durationMS(res.Duration)})
	// Publishing the task list is session state, not just a tool result: surface
	// it to the UI so the plan panel updates live.
	if call.Function.Name == "todo" && !res.Error {
		emit(Event{Type: "todos", Todos: sess.TodosSnapshot()})
	}
	// Same for the orchestrator board: any subagent edit should repaint the
	// command bridge's current / paused / done sections without a poll.
	if call.Function.Name == "subagent" && !res.Error && a.Subs != nil {
		snap := a.Subs.Snapshot()
		emit(Event{Type: "subagents", Subagents: &snap})
	}
	return res
}

func (a *Agent) Root() string {
	_, _, gov := a.cfg()
	return gov.Root
}

// neededAccess reports which sandbox bits a call requires when the user has
// approved it: reads for read-only tools, writes for mutating tools, and exec
// for shell commands. A write also implies read, since an edit must read the
// file it rewrites.
func (a *Agent) neededAccess(call session.ToolCall) tools.Access {
	switch {
	case governor.IsReadTool(call.Function.Name):
		return tools.AccessRead
	case governor.IsWriteTool(call.Function.Name):
		return tools.AccessRead | tools.AccessWrite
	case call.Function.Name == "bash":
		return tools.AccessExec
	}
	return 0
}

// accessContext builds the per-call context: it carries the union of the
// session's granted capabilities and any one-off approval, so the file tools
// and the shell sandbox know what the user has actually allowed.
func (a *Agent) accessContext(ctx context.Context, sess *session.Session, call session.ToolCall, once tools.Access) context.Context {
	var acc tools.Access
	if sess != nil {
		if sess.AllowedCapability(governor.CapReadOutside) {
			acc |= tools.AccessRead
		}
		if sess.AllowedCapability(governor.CapWriteOutside) {
			acc |= tools.AccessRead | tools.AccessWrite
		}
		if sess.AllowedCapability(governor.CapExecOutside) {
			acc |= tools.AccessExec
		}
	}
	// A one-off approval only unlocks the bits this specific call needs, so an
	// approved read cannot be leaned on by a later write.
	acc |= once & a.neededAccess(call)
	return tools.WithAccess(ctx, acc)
}

// askUser escalates to the connected UI.
func (a *Agent) askUser(ctx context.Context, sess *session.Session, call session.ToolCall, dec governor.Decision, emit Emit) (PermitResponse, error) {
	if a.broker == nil {
		return PermitResponse{}, fmt.Errorf("no UI connected for approval")
	}
	if a.NoEscalation {
		// A subagent must never block: the orchestrator's turn is still running,
		// so no human can answer. Refuse cleanly and let the model adapt.
		return PermitResponse{}, fmt.Errorf("needs approval (%s) but subagents cannot prompt the user; do this step directly instead", dec.Reason)
	}
	key := session.MemoryKey(call.Function.Name, call.Function.Arguments)
	req := PermitRequest{
		ID:        call.ID,
		Tool:      call.Function.Name,
		Args:      call.Function.Arguments,
		Reason:    dec.Reason,
		Risk:      dec.Risk,
		MemoryKey: key,
	}
	_, _, gov := a.cfg()
	// bash always reaches outside its own sandbox unless the user is told
	// otherwise, so it is treated as an outside-scope call so the card can
	// offer the exec grant.
	outside := !gov.InsideRoot(call.Function.Arguments) || call.Function.Name == "bash"
	emit(Event{
		Type: "permission_request", Tool: call.Function.Name, Args: call.Function.Arguments,
		CallID: call.ID, Reason: dec.Reason, Risk: dec.Risk,
		Outside:      outside,
		OutsideScope: governor.CapabilityFor(call.Function.Name, outside),
		Diff:         a.editDiff(call),
	})
	return a.broker.Request(ctx, req)
}

// editDiff computes the colored-preview diff for an edit awaiting approval. It
// is read-only; a malformed call simply yields no diff.
func (a *Agent) editDiff(call session.ToolCall) []tools.DiffLine {
	if call.Function.Name != "edit" {
		return nil
	}
	var ea tools.EditArgs
	if err := json.Unmarshal([]byte(call.Function.Arguments), &ea); err != nil {
		return nil
	}
	abs, err := tools.ResolvePath(a.Root(), ea.Path)
	if err != nil {
		return nil
	}
	diff, _ := tools.PreviewEdit(abs, ea)
	return diff
}

// deniedResult turns a blocked tool call into a tool result the model can read
// and react to: the denial reason, who decided it, and a nudge to adapt instead
// of repeating the call. This is what lets the agent continue the turn (try a
// safer path, ask the user, or explain the blocker) rather than stopping.
func deniedResult(reason, layer string) tools.Result {
	who := "the policy engine"
	switch layer {
	case "judge":
		who = "the safety judge"
	case "user":
		who = "the user"
	case "memory":
		who = "session policy"
	}
	msg := "Blocked by " + who + "."
	if strings.TrimSpace(reason) != "" {
		msg += " Reason: " + reason + "."
	}
	msg += " Do not retry this exact call. Adapt: try a different approach inside the project root, or ask the user how to proceed."
	return tools.Result{Output: msg, Error: true}
}

// drainQueue pulls every queued user message and appends them to the transcript
// as user messages. Returns how many were folded in. All queued messages are
// appended before the next model call, so a whole batch sent mid-turn is
// answered together in the next round.
func (a *Agent) drainQueue(sess *session.Session, emit Emit) int {
	if a.DrainQueue == nil {
		return 0
	}
	n := 0
	for _, p := range a.DrainQueue() {
		if p.Empty() {
			continue
		}
		emit(Event{Type: "user", Text: p.Text, Images: p.Images})
		sess.Append(session.Message{Role: session.RoleUser, Content: p.Text, Images: p.Images})
		n++
	}
	return n
}

func lastUserSummary(sess *session.Session) string {
	msgs := sess.Snapshot()
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == session.RoleUser {
			s := strings.TrimSpace(msgs[i].Content)
			if len(s) > 500 {
				s = s[:500]
			}
			return s
		}
	}
	return ""
}

func (a *Agent) toolSchemas() []provider.ToolSchema {
	all := a.Tools.All()
	out := make([]provider.ToolSchema, 0, len(all))
	for _, t := range all {
		out = append(out, provider.ToolSchema{
			Type: "function",
			Function: provider.FunctionDef{
				Name:        t.Name(),
				Description: t.Description(),
				Parameters:  t.Schema(),
			},
		})
	}
	return out
}
