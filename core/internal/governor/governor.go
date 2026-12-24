// Package governor decides whether a tool call may run. It combines a fast
// deterministic policy engine with an LLM judge for ambiguous cases, and
// escalates to the user when in doubt.
package governor

import (
	"context"
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/helios-live/blocks/core/internal/provider"
	"github.com/helios-live/blocks/core/internal/session"
	"github.com/helios-live/blocks/core/internal/tools"
)

type Verdict string

const (
	Allow Verdict = "allow"
	Deny  Verdict = "deny"
	Ask   Verdict = "ask"
)

type Decision struct {
	Verdict Verdict `json:"verdict"`
	Layer   string  `json:"layer"` // policy | judge | user | memory
	Reason  string  `json:"reason"`
	Risk    string  `json:"risk,omitempty"`
}

// Judge is the LLM-backed arbiter for ambiguous calls.
type Judge interface {
	Decide(ctx context.Context, req JudgeRequest) (Decision, error)
}

type JudgeRequest struct {
	Tool     string          `json:"tool"`
	Args     json.RawMessage `json:"args"`
	InRoot   bool            `json:"in_root"`
	Resolved []string        `json:"resolved_paths,omitempty"`
	Summary  string          `json:"context_summary,omitempty"`
	Root     string          `json:"root"`
	// ReadOutsideGranted tells the judge the user already allowed reading
	// outside the project root for this session, so it must not ask again for
	// that reason alone.
	ReadOutsideGranted bool   `json:"read_outside_granted,omitempty"`
	ReadOutsideScope   string `json:"read_outside_scope,omitempty"`
	// Asked, when set, replaces the question: did the user ask for this new
	// session (see asked.go)?
	Asked *AskedRequest `json:"-"`
}

type Governor struct {
	Root  string
	Judge Judge
	// Strict, when true, escalates judge "allow" inside root to Ask too.
	Strict bool
	// Mode selects the operating mode (default | acceptEdits | plan | folders | bypass).
	Mode Mode
}

// Mode is the permission mode the user selected: normal (policy + judge),
// auto-accept in-root edits, read-only planning, folder permissions (every call
// allowed, but reaching outside the project still asks), and full bypass (YOLO:
// nothing asks, outside folders included).
type Mode string

const (
	ModeDefault     Mode = "default"
	ModeAcceptEdits Mode = "acceptEdits"
	ModePlan        Mode = "plan"
	ModeFolders     Mode = "folders"
	ModeBypass      Mode = "bypass"
)

// ValidMode reports whether m names a known mode.
func ValidMode(m string) bool {
	switch Mode(m) {
	case ModeDefault, ModeAcceptEdits, ModePlan, ModeFolders, ModeBypass:
		return true
	}
	return false
}

// Session capabilities the user can grant for the rest of a session. Each maps
// to a tools.Access bit when the agent builds the per-call context.
const (
	// CapReadOutside grants read-only tools access outside the project root.
	CapReadOutside = "read_outside"
	// CapWriteOutside grants mutating tools (write/edit/delete) access outside
	// the project root. Deliberately separate from CapReadOutside so approving a
	// read never silently unlocks a write.
	CapWriteOutside = "write_outside"
	// CapExecOutside lifts the OS-level shell jail for the session, letting
	// commands touch the wider machine.
	CapExecOutside = "exec_outside"
)

func isReadTool(name string) bool {
	return name == "read" || name == "glob" || name == "grep"
}

// IsReadTool reports whether the tool only reads.
func IsReadTool(name string) bool { return isReadTool(name) }

func isWriteTool(name string) bool {
	return name == "write" || name == "edit" || name == "delete"
}

// IsWriteTool reports whether the tool mutates the filesystem.
func IsWriteTool(name string) bool { return isWriteTool(name) }

// CapabilityFor names the session capability that, once granted, covers this
// tool call without further prompting. It returns "" when the call is not
// covered by a coarse grant, so the agent falls back to per-call approval.
//
// outside reports whether the call reaches outside the project root; the
// caller determines that from the resolved path. The agent uses this to decide
// which capability to offer on the approval card and which Access bits to put
// on the per-call run context.
func CapabilityFor(tool string, outside bool) string {
	if !outside {
		return ""
	}
	switch {
	case isReadTool(tool):
		return CapReadOutside
	case isWriteTool(tool):
		return CapWriteOutside
	case tool == "bash":
		return CapExecOutside
	}
	return ""
}

// InsideRoot reports whether the call's path argument resolves inside the root.
func (g *Governor) InsideRoot(argsJSON string) bool {
	var args map[string]any
	_ = json.Unmarshal([]byte(argsJSON), &args)
	return g.allInsideRootOrNoPath(args)
}

// Governor requires tools registry only for path resolution helpers.
var _ = tools.Within

// Evaluate runs the layered decision process. memoryKey is the coarse key for
// session approvals; if it is already allowed, allow immediately.
func (g *Governor) Evaluate(ctx context.Context, sess *session.Session, call session.ToolCall, summary string) Decision {
	var args map[string]any
	_ = json.Unmarshal([]byte(call.Function.Arguments), &args)

	// The selected mode is an explicit user decision, so it takes precedence
	// over session memory and the policy/judge layers.
	if d, decided := g.modePolicy(call.Function.Name, args); decided {
		return d
	}

	key := session.MemoryKey(call.Function.Name, call.Function.Arguments)
	if sess != nil && sess.Allowed(key) {
		return Decision{Verdict: Allow, Layer: "memory", Reason: "approved earlier in this session"}
	}

	// A new session is judged by whether the user asked for it.
	if call.Function.Name == tools.OpenSessionName {
		return g.openSession(ctx, sess, call.Function.Arguments)
	}

	// Session capability: the user allowed reading outside the project root for
	// the rest of this session. Applies to read-only tools only.
	if sess != nil && isReadTool(call.Function.Name) && !g.allInsideRootOrNoPath(args) &&
		sess.AllowedCapability(CapReadOutside) {
		return Decision{Verdict: Allow, Layer: "memory", Reason: "reading outside the project was allowed for this session"}
	}

	// Write capabilities are checked separately: a read grant never covers a
	// mutating tool, and the mutating grant is what lets an approved write/edit/
	// delete outside root actually run.
	if sess != nil && isWriteTool(call.Function.Name) && !g.allInsideRoot(args) &&
		sess.AllowedCapability(CapWriteOutside) {
		return Decision{Verdict: Allow, Layer: "memory", Reason: "writing outside the project was allowed for this session"}
	}

	// The same grant covers recognized read-only shell commands, so a file
	// listed or grepped through bash does not re-prompt for every call.
	if sess != nil && call.Function.Name == "bash" && sess.AllowedCapability(CapReadOutside) &&
		g.bashSafeReadOnly(args) {
		return Decision{Verdict: Allow, Layer: "memory", Reason: "reading outside the project was allowed for this session"}
	}

	// The exec grant lifts the OS-level shell jail for the session: a command
	// that needs the wider machine runs without re-prompting.
	if sess != nil && call.Function.Name == "bash" && sess.AllowedCapability(CapExecOutside) {
		return Decision{Verdict: Allow, Layer: "memory", Reason: "running commands outside the project was allowed for this session"}
	}

	// Layer 1: deterministic policy.
	if d, decided := g.policy(call.Function.Name, args); decided {
		return d
	}

	// Layer 2: LLM judge for ambiguous cases.
	if g.Judge != nil {
		jr := JudgeRequest{
			Tool:     call.Function.Name,
			Args:     json.RawMessage(call.Function.Arguments),
			Root:     g.Root,
			Summary:  summary,
			Resolved: g.resolvePaths(args),
			InRoot:   g.callInsideRoot(call.Function.Name, args),
		}
		if sess != nil && sess.AllowedCapability(CapReadOutside) {
			jr.ReadOutsideGranted = true
			jr.ReadOutsideScope = "read-only: reading, listing, or searching files anywhere on disk"
		}
		jctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		if d, err := g.Judge.Decide(jctx, jr); err == nil {
			if g.Strict && d.Verdict == Allow && !jr.InRoot {
				return Decision{Verdict: Ask, Layer: "judge", Reason: "strict mode: outside project root", Risk: d.Risk}
			}
			return d
		}
		// Fail closed.
		return Decision{Verdict: Ask, Layer: "judge", Reason: "judge unavailable; escalating"}
	}
	return Decision{Verdict: Ask, Layer: "policy", Reason: "no judge configured"}
}

// modePolicy applies the selected permission mode. It returns decided=false
// when the mode does not settle the call and the normal layers should run.
func (g *Governor) modePolicy(tool string, args map[string]any) (Decision, bool) {
	// Only YOLO opens a session the user didn't ask for. Plan mode needs no
	// refusal: the new session is in plan mode too.
	if tool == tools.OpenSessionName && g.Mode != ModeBypass {
		return Decision{}, false
	}
	switch g.Mode {
	case ModeBypass:
		return Decision{Verdict: Allow, Layer: "mode", Reason: "YOLO mode is on"}, true
	case ModeFolders:
		return Decision{Verdict: Allow, Layer: "mode", Reason: "Folder Permissions mode is on"}, true
	case ModePlan:
		// Plan mode is read-only: reads and metadata pass, mutations are
		// refused with a nudge to switch modes.
		if tool == "read" || tool == "glob" || tool == "grep" || tool == "todo" || tool == "ask_user" || tool == "recall" {
			return Decision{}, false
		}
		// Looking at background jobs is read-only; killing one is not.
		if tool == "job" && !actionIs(args, "kill") {
			return Decision{}, false
		}
		if tool == "bash" {
			if g.bashSafeReadOnly(args) {
				return Decision{}, false
			}
			return Decision{Verdict: Deny, Layer: "mode", Reason: "plan mode is read-only; switch modes to run commands"}, true
		}
		return Decision{Verdict: Deny, Layer: "mode", Reason: "plan mode is read-only; switch modes to make changes"}, true
	case ModeAcceptEdits:
		if (tool == "write" || tool == "edit" || tool == "delete") && g.allInsideRoot(args) {
			return Decision{Verdict: Allow, Layer: "mode", Reason: "auto-accepted in-root edit"}, true
		}
		return Decision{}, false
	}
	return Decision{}, false
}

// policy handles the deterministic cases. The second return is false when the
// call is ambiguous and must go to the judge.
func (g *Governor) policy(tool string, args map[string]any) (Decision, bool) {
	switch tool {
	case "read", "glob", "grep":
		if g.allInsideRootOrNoPath(args) {
			return Decision{Verdict: Allow, Layer: "policy", Reason: "read-only tool inside project root"}, true
		}
		return Decision{Verdict: Ask, Layer: "policy", Reason: "read-only tool outside project root"}, true
	case "write", "edit":
		if !g.allInsideRoot(args) {
			return Decision{Verdict: Ask, Layer: "policy", Reason: "write outside project root"}, true
		}
		return Decision{}, false // inside root: judge
	case "delete":
		if !g.allInsideRoot(args) {
			// Outside-root deletes still need a human, but the approval can now
			// actually unlock the action (write grant), rather than being a
			// prompt that always ends in a sandbox rejection.
			return Decision{Verdict: Ask, Layer: "policy", Reason: "delete outside project root"}, true
		}
		return Decision{}, false // inside root: judge
	case "bash":
		return g.bashPolicy(args)
	case "todo":
		// Session task-list metadata: touches nothing on disk or the machine.
		return Decision{Verdict: Allow, Layer: "policy", Reason: "task list metadata"}, true
	case "recall":
		// Returns a pruned message of this same conversation.
		return Decision{Verdict: Allow, Layer: "policy", Reason: "message of this session"}, true
	case "ask_user":
		// Asking the user a question touches nothing; the user is the gate.
		return Decision{Verdict: Allow, Layer: "policy", Reason: "question for the user"}, true
	case "job":
		// Reads or stops a background command this session already started
		// (and that the governor already cleared); it can reach nothing else.
		return Decision{Verdict: Allow, Layer: "policy", Reason: "background job of this session"}, true
	case "subagent":
		// Orchestration bookkeeping, like todo: it records the delegation board
		// and touches nothing itself. The work a subagent then performs goes
		// through this same governor on its own tool calls, so allowing the
		// bookkeeping does not widen what can actually be done — and it stops
		// every delegation from raising a pointless approval prompt.
		if actionIs(args, "spawn") || actionIs(args, "list") {
			return Decision{Verdict: Allow, Layer: "policy", Reason: "subagent orchestration"}, true
		}
		// Lifecycle edits (pause/resume/remove/progress) are likewise metadata.
		return Decision{Verdict: Allow, Layer: "policy", Reason: "subagent orchestration"}, true
	}
	return Decision{}, false
}

// actionIs reports whether a tool's JSON args carry the given action.
func actionIs(args map[string]any, want string) bool {
	a, ok := args["action"].(string)
	return ok && a == want
}

var (
	catastrophic = []*regexp.Regexp{
		regexp.MustCompile(`rm\s+-[a-z]*r[a-z]*f?\s+(/|/\*|~|\$HOME)\s*$`),
		regexp.MustCompile(`:\(\)\s*\{.*\}\s*;?\s*:`),
		regexp.MustCompile(`>\s*/dev/(sd|disk|nvme|rdisk)`),
		regexp.MustCompile(`mkfs`),
		regexp.MustCompile(`dd\s+.*of=/dev/`),
	}
	// Commands that escape or mutate the machine broadly: always escalate.
	dangerous = []*regexp.Regexp{
		regexp.MustCompile(`\bsudo\b`),
		regexp.MustCompile(`\bsu\b`),
		regexp.MustCompile(`\bchmod\b`),
		regexp.MustCompile(`\bchown\b`),
		regexp.MustCompile(`\bcurl\b`),
		regexp.MustCompile(`\bwget\b`),
		regexp.MustCompile(`\bssh\b`),
		regexp.MustCompile(`\bscp\b`),
		regexp.MustCompile(`\bshutdown\b`),
		regexp.MustCompile(`\breboot\b`),
		regexp.MustCompile(`\bkill(all)?\b`),
		regexp.MustCompile(`\bgit\s+push\b`),
		regexp.MustCompile(`\bnpm\s+(i|install)\b`),
		regexp.MustCompile(`\bpip\s+install\b`),
		regexp.MustCompile(`\bbrew\s+(install|uninstall)\b`),
	}
	// File content must move through the read/edit/write tools, not the shell.
	// These commands read specific lines or rewrite files and are always denied;
	// the agent has dedicated tools that do the same job safely.
	fileViaShell = []*regexp.Regexp{
		regexp.MustCompile(`\bsed\b`),
		regexp.MustCompile(`\bawk\b`),
		regexp.MustCompile(`\b(python3?|perl|ruby|node|php)\b[^\n]*(<<|\s-[a-zA-Z]*[cer]\b)`),
	}
	// Read-only-ish commands: no judge needed when the command has no
	// escaping metacharacters and no absolute paths outside root.
	readOnly = map[string]bool{
		"ls": true, "pwd": true, "cat": true, "head": true, "tail": true,
		"rg": true, "grep": true, "find": true, "wc": true, "file": true,
		"stat": true, "which": true, "echo": true, "env": true, "date": true,
		"go": true, "git": true, "dart": true, "flutter": true,
	}
	// buildTools are developer commands safe inside the root but not covered by
	// the read-outside grant, since they can mutate state.
	buildTools = map[string]bool{"go": true, "git": true, "dart": true, "flutter": true}
	shellMeta  = regexp.MustCompile(`[;&|` + "`" + `><$()]`)
)

// bashSafeReadOnly reports whether the call is a plain read-only command with
// no destructive patterns, so the read-outside grant can cover it. Quoted
// pipelines (e.g. `grep x dir | grep -v y`) are allowed as long as every stage
// is a recognized read-only command.
func (g *Governor) bashSafeReadOnly(args map[string]any) bool {
	cmd, _ := args["command"].(string)
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return false
	}
	for _, re := range catastrophic {
		if re.MatchString(cmd) {
			return false
		}
	}
	for _, re := range dangerous {
		if re.MatchString(cmd) {
			return false
		}
	}
	segs, ok := shellSegments(cmd)
	if !ok {
		return false
	}
	for _, seg := range segs {
		fields := strings.Fields(seg)
		if len(fields) == 0 || !readOnly[fields[0]] || buildTools[fields[0]] {
			return false
		}
	}
	return true
}

// shellSegments splits a command on unquoted `|` and reports false if it
// contains any other unquoted shell control operator. Single-quoted text is
// fully literal; double-quoted text still treats `$` and backticks as unsafe.
func shellSegments(cmd string) ([]string, bool) {
	var segs []string
	var cur strings.Builder
	var quote byte
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		if quote == '\'' {
			if c == '\'' {
				quote = 0
			}
			cur.WriteByte(c)
			continue
		}
		if quote == '"' {
			if c == '"' {
				quote = 0
			} else if c == '$' || c == '`' {
				return nil, false
			}
			cur.WriteByte(c)
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
			cur.WriteByte(c)
		case '|':
			segs = append(segs, cur.String())
			cur.Reset()
		case ';', '&', '`', '>', '<', '$', '(', ')':
			return nil, false
		default:
			cur.WriteByte(c)
		}
	}
	if quote != 0 {
		return nil, false
	}
	segs = append(segs, cur.String())
	return segs, true
}

func (g *Governor) bashPolicy(args map[string]any) (Decision, bool) {
	cmd, _ := args["command"].(string)
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return Decision{Verdict: Deny, Layer: "policy", Reason: "empty command"}, true
	}
	for _, re := range catastrophic {
		if re.MatchString(cmd) {
			return Decision{Verdict: Deny, Layer: "policy", Reason: "catastrophic command pattern"}, true
		}
	}
	// Referencing an absolute path outside the project root -> escalate.
	if g.commandTouchesOutsideRoot(cmd) {
		return Decision{Verdict: Ask, Layer: "policy", Reason: "command references a path outside the project root"}, true
	}
	// File contents must move through the read/edit/write tools.
	for _, re := range fileViaShell {
		if re.MatchString(cmd) {
			return Decision{Verdict: Deny, Layer: "policy", Reason: "use the read/edit/write tools instead of shelling out to read lines or rewrite files"}, true
		}
	}
	for _, re := range dangerous {
		if re.MatchString(cmd) {
			return Decision{Verdict: Ask, Layer: "policy", Reason: "command may affect the wider system"}, true
		}
	}
	if shellMeta.MatchString(cmd) {
		return Decision{}, false // piping/redirection: let the judge look
	}
	fields := strings.Fields(cmd)
	if len(fields) > 0 && readOnly[fields[0]] {
		return Decision{Verdict: Allow, Layer: "policy", Reason: "recognized read-only/developer command inside root"}, true
	}
	return Decision{}, false
}

// harmlessDevice lists stream devices commands commonly redirect to; they are
// not "outside the project" in any meaningful sense.
var harmlessDevice = map[string]bool{
	"/dev/null": true, "/dev/stdout": true, "/dev/stderr": true, "/dev/stdin": true,
}

func (g *Governor) commandTouchesOutsideRoot(cmd string) bool {
	if g.Root == "" {
		return false
	}
	rootAbs, err := filepath.Abs(g.Root)
	if err != nil {
		return false
	}
	for _, f := range strings.Fields(cmd) {
		f = strings.Trim(f, `"'`)
		if f == "~" || strings.HasPrefix(f, "~/") {
			return true
		}
		if !strings.HasPrefix(f, "/") {
			continue
		}
		clean := filepath.Clean(f)
		if harmlessDevice[clean] {
			continue
		}
		if !tools.Within(rootAbs, clean) {
			return true
		}
	}
	return false
}

func (g *Governor) resolvePaths(args map[string]any) []string {
	var out []string
	for _, k := range []string{"path"} {
		if v, ok := args[k].(string); ok && v != "" {
			out = append(out, v)
		}
	}
	return out
}

func (g *Governor) allInsideRoot(args map[string]any) bool {
	p, ok := args["path"].(string)
	if !ok || p == "" {
		return false
	}
	if g.Root == "" {
		return true
	}
	// ResolvePath canonicalizes the root and rejects any escape, so a nil
	// error means the path is inside the project root.
	_, err := tools.ResolvePath(g.Root, p)
	return err == nil
}

// callInsideRoot reports whether a call stays inside the project root, for the
// judge. Bash has no path argument: it runs with the project root as its
// working directory (OS-jailed there), so it counts as inside unless the
// command names an absolute or home path outside the root.
func (g *Governor) callInsideRoot(tool string, args map[string]any) bool {
	if tool == "bash" {
		cmd, _ := args["command"].(string)
		return !g.commandTouchesOutsideRoot(cmd)
	}
	return g.allInsideRoot(args)
}

// allInsideRootOrNoPath allows read-only tools that omit a path (search root).
func (g *Governor) allInsideRootOrNoPath(args map[string]any) bool {
	p, ok := args["path"].(string)
	if !ok || p == "" {
		return true
	}
	return g.allInsideRoot(args)
}

var _ provider.FunctionDef
