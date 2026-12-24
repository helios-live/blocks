// Package agent implements the core loop: prompt -> model -> tool calls ->
// governor -> tool results -> model -> ... until a final answer.
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/helios-live/blocks/core/internal/claudecode"
	"github.com/helios-live/blocks/core/internal/governor"
	"github.com/helios-live/blocks/core/internal/orchestrator"
	"github.com/helios-live/blocks/core/internal/provider"
	"github.com/helios-live/blocks/core/internal/session"
	"github.com/helios-live/blocks/core/internal/tools"
)

type Event struct {
	Type      string `json:"type"` // token | reasoning | thinking | tool_call | tool_output | tool_result | permission_request | audit | error | done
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
	// Jobs carries the js tool's background jobs on a "jobs" event.
	Jobs []tools.LocJob `json:"jobs,omitempty"`
	// Todos carries the session task list on a "todos" event.
	Todos []session.Todo `json:"todos,omitempty"`
	// Subagents carries the orchestrator board on a "subagents" event, grouped
	// into the current / paused / done sections the command bridge renders.
	Subagents *orchestrator.Snapshot `json:"subagents,omitempty"`
	// Images carries a user message's attachments on "user"/"queued" events.
	Images []session.Image `json:"images,omitempty"`
	// Questions carries an ask_user prompt on a "question" event, and the
	// questions answered on an "answered" event.
	Questions []tools.Question `json:"questions,omitempty"`
	// Answers carries the user's replies on an "answered" event.
	Answers []tools.Answer `json:"answers,omitempty"`
	// TokIn / TokOut are one model call's prompt and completion tokens, on a
	// "usage" event.
	TokIn  int `json:"tok_in,omitempty"`
	TokOut int `json:"tok_out,omitempty"`
	// The part of TokIn read from and written to the prompt cache.
	TokRead  int `json:"tok_read,omitempty"`
	TokWrite int `json:"tok_write,omitempty"`
	// Cost is in USD at API prices, where the backend reports it: on a "usage"
	// event at the end of a Claude Code run, and on "pruned" (with TokIn and
	// TokOut) for the call that picked the messages.
	Cost float64 `json:"cost,omitempty"`
	// A prune sends "pruning", then "pruned" (Text is the error if it failed).
	// Count / Freed are how many messages a "pruned" event dropped from the
	// model's context, and roughly how many tokens that freed.
	Count int `json:"count,omitempty"`
	Freed int `json:"freed,omitempty"`
	// Title and Root describe the new session on a "session_opened" event,
	// whose Text is its first message.
	Title string `json:"title,omitempty"`
	Root  string `json:"root,omitempty"`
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
	// Answers are the user's replies when the request was an ask_user
	// question set, one per question. Nil means it was dismissed.
	Answers []tools.Answer `json:"answers,omitempty"`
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

	// Instructions is the user's global instruction file (~/.config/blocks/AGENTS.md
	// or ~/.claude/CLAUDE.md), appended to the system prompt of every turn. Nil
	// when the user has none.
	Instructions *InstructionFile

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

	// LocJobs, when set, gives the js tool a host for the background jobs a
	// call starts: the UI hears about them and the session is woken when one
	// ends unseen.
	LocJobs func(callID string) *tools.JobHost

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
	// lastPrompt is the prompt_tokens the provider reported for the last
	// model call (the context popup shows it next to its estimate).
	lastPrompt atomic.Int64
	// costSID / costSum are the last Claude Code conversation and its cost so
	// far, which it reports as a running total (only the running turn uses them).
	costSID string
	costSum float64

	// Window, when set, reports the model's context length (0 = unknown).
	// pruneFloor is the context size below which a full context is not pruned
	// again; see prune.go (only the running turn touches it).
	Window     func(context.Context) int
	pruneFloor int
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

// statusGuide teaches the ```status block the web UI renders as an action
// inbox. It is shared with the loc provider, which otherwise uses loc's own prompt.
const statusGuide = `Status cards: whenever a reply reports on work (what you did, what failed or is
blocked, what the user has to do, or a choice they must make), write it as a
fenced block tagged "status" holding JSON instead of prose. The app renders it
as an interactive card. This applies to answers passed to finish() too. Use
prose only for plain answers and explanations. Keys, all optional:
  "headline": one line;
  "decide": [{"q": question, "ctx": area, "options": [choices]}];
  "todo": [{"title", "detail", "url", "cmd", "waits": what it waits on}] in order;
  "done", "blocked", "skipped", "open": [text or {"text", "detail"}].
Strings may use inline markdown; keep each item to a few words and don't repeat
the card in prose. Example:
` + "```status" + `
{"headline": "PR #111 open; main is protected",
 "done": [{"text": "Pushed af2052d", "detail": "42/42 pass"}],
 "todo": [{"title": "Merge #111", "url": "https://…/pulls/111"},
          {"title": "Tag v0.2.0", "cmd": "git tag v0.2.0 origin/main && git push origin v0.2.0", "waits": "merge"}],
 "decide": [{"q": "Run go mod tidy in Commune now?", "options": ["Yes", "Later"]}]}
` + "```"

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

When you need the user's guidance (an ambiguous request, a real choice between
approaches, or a tradeoff only they can make), use "ask_user" with a few clear
options instead of guessing or ending your turn with a question.

` + statusGuide + `

All file paths are relative to the project root. Some tool calls require approval;
if one is denied, adapt and continue or explain why you are blocked.`

// Run executes the loop for one user turn. It blocks until the turn completes.
func (a *Agent) Run(ctx context.Context, sess *session.Session, userText string, emit Emit) error {
	return a.RunPrompt(ctx, sess, session.Prompt{Text: userText}, emit)
}

// RunPrompt is Run for a prompt that may carry image attachments.
func (a *Agent) RunPrompt(ctx context.Context, sess *session.Session, in session.Prompt, emit Emit) error {
	// The global instruction file, when the user has one, rides at the end of
	// the system prompt so it can refine the built-in guidance without having
	// to restate it. Both backends get it: the Claude path forwards this string
	// as --system-prompt.
	system := a.System
	if system == "" {
		system = defaultSystem
	}
	if block := a.Instructions.Block(); block != "" {
		system += "\n\n" + block
	}
	// A fresh run starts with the queue drained, so any earlier "send now"
	// has been honoured.
	a.takeInterject()
	if cc := a.Claude(); cc != nil {
		return a.runClaude(ctx, cc, sess, in, system, emit)
	}
	sess.Append(session.Message{Role: session.RoleUser, Content: in.Text, Images: in.Images})

	// The round loop runs until the model stops asking for tools (and the user
	// queue is empty). Cancellation is the only way out; there is no step cap.
	for {
		if ctx.Err() != nil {
			emit(Event{Type: "error", Text: "cancelled"})
			return ctx.Err()
		}

		// Fold in anything the user queued while the previous round was running.
		// All pending messages join the transcript now, so this round's model
		// call sees them together. This also honours a "send now".
		a.takeInterject()
		a.drainQueue(sess, emit)

		msgs := append([]session.Message{{Role: session.RoleSystem, Content: system}}, sess.SnapshotForModel()...)
		emit(Event{Type: "thinking"})
		client, model, _ := a.cfg()
		result, err := client.ChatStream(ctx, provider.ChatRequest{
			Model:    model,
			Messages: msgs,
			Tools:    a.toolSchemas(), // a prune adds recall
		}, func(d provider.Delta) {
			// Thinking arrives before (and separately from) the answer, so it
			// is surfaced as its own event and never mixed into the prose.
			if d.Reasoning != "" {
				emit(Event{Type: "reasoning", Text: d.Reasoning})
			}
			if d.Content != "" {
				emit(Event{Type: "token", Text: d.Content})
			}
		})
		if err != nil {
			emit(Event{Type: "error", Text: err.Error()})
			return err
		}

		if result.Usage != nil && result.Usage.PromptTokens > 0 {
			a.lastPrompt.Store(int64(result.Usage.PromptTokens))
		}
		if u := result.Usage; u != nil && (u.PromptTokens > 0 || u.CompletionTokens > 0) {
			emit(Event{Type: "usage", TokIn: u.PromptTokens, TokOut: u.CompletionTokens})
		}
		sess.Append(session.Message{
			Role:      session.RoleAssistant,
			Content:   result.Content,
			ToolCalls: result.ToolCalls,
			// Reasoning: result.Reasoning,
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
		c = tools.WithOutput(a.toolContext(c), func(chunk string) {
			emit(Event{Type: "tool_output", Tool: call.Function.Name, CallID: call.ID, Text: chunk})
		})
		if ask := a.asker(sess, call, emit); ask != nil {
			c = tools.WithAsker(c, ask)
		}
		c = tools.WithJSSession(c, sess.ID)
		if a.LocJobs != nil {
			c = tools.WithJobHost(c, a.LocJobs(call.ID))
		}
		return c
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
	// YOLO reaches outside the project without asking: every bit is granted,
	// so file tools, the shell and fs.request folder grants never prompt.
	if _, _, gov := a.cfg(); gov != nil && gov.Mode == governor.ModeBypass {
		return tools.WithAccess(ctx, tools.AccessRead|tools.AccessWrite|tools.AccessExec)
	}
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

// asker returns how an ask_user call reaches the user: a "question" event for
// the UI, then a wait on the broker for the answer. Nil when nobody can answer
// (no UI, or a subagent, which must never block the orchestrator's turn).
func (a *Agent) asker(sess *session.Session, call session.ToolCall, emit Emit) tools.Asker {
	if a.broker == nil || a.NoEscalation {
		return nil
	}
	return func(ctx context.Context, qs []tools.Question) ([]tools.Answer, error) {
		// A "send now" withdraws the question, just like an approval prompt.
		actx, stop := a.untilInterject(ctx)
		defer stop()
		emit(Event{Type: "question", Tool: call.Function.Name, Args: call.Function.Arguments, CallID: call.ID, Questions: qs})
		resp, err := a.broker.Request(actx, PermitRequest{ID: call.ID, Tool: call.Function.Name, Args: call.Function.Arguments})
		if err != nil {
			if ctx.Err() == nil && a.interjected() {
				return nil, fmt.Errorf("the user sent a new message instead of answering; read it first")
			}
			return nil, err
		}
		// Keep the exchange in the transcript: live via "answered", and in
		// the session so a reload shows it too.
		if sess != nil {
			qj, _ := json.Marshal(qs)
			aj, _ := json.Marshal(resp.Answers)
			sess.AddAsk(session.AskRecord{CallID: call.ID, Tool: call.Function.Name, Questions: qj, Answers: aj})
		}
		emit(Event{Type: "answered", Tool: call.Function.Name, CallID: call.ID, Questions: qs, Answers: resp.Answers})
		return resp.Answers, nil
	}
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
		if t.Name() == "js" {
			continue // the loc provider's own tool (see runClaude)
		}
		if hidden(t) {
			continue
		}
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
