package agent

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/helios-live/blocks/core/internal/session"
	"github.com/helios-live/blocks/core/internal/tools"
)

// The context report is what the composer's context popup shows: the pieces
// the next model call is built from, each with an estimated token count, and
// the exact text of each piece on request.
//
// Counts are estimates (about four characters per token; images a flat
// imageTokens), because no tokenizer is shipped and the providers differ.
// The provider path also records the prompt_tokens the provider reported for
// the last request, which the UI shows next to the estimate.

const imageTokens = 1600

// countExact turns on exact counts from Anthropic's count_tokens endpoint
// (tests switch it off to stay offline).
var countExact = true

// ContextItem is one inspectable piece: a tool, a message, a prompt block.
type ContextItem struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Detail string `json:"detail,omitempty"`
	Tokens int    `json:"tokens"`
	// Exact is set when Tokens came from the API's token count, not an estimate.
	Exact bool `json:"exact,omitempty"`
	// Pruned is set on a message whose content or call was replaced by a note.
	Pruned bool `json:"pruned,omitempty"`
	images int
	// Content is the exact text sent to the model. The list endpoint leaves it
	// out (it can be large); GET /context?item=<id> returns it.
	Content string `json:"content,omitempty"`
}

// ContextSection groups items into one category of the breakdown.
type ContextSection struct {
	Key    string        `json:"key"`
	Label  string        `json:"label"`
	Tokens int           `json:"tokens"`
	Exact  bool          `json:"exact,omitempty"`
	Note   string        `json:"note,omitempty"`
	Items  []ContextItem `json:"items"`
	extra  int           // tokens the section adds beyond its items (the tools preamble)
}

// ContextReport is the whole breakdown for one session.
type ContextReport struct {
	Backend  string           `json:"backend"`
	Model    string           `json:"model"`
	Total    int              `json:"total"`
	Sections []ContextSection `json:"sections"`
	// Measured is the prompt_tokens the provider reported for the last model
	// call of this agent, 0 when unknown.
	Measured int    `json:"measured,omitempty"`
	Note     string `json:"note,omitempty"`
}

// EstimateTokens is the rough count used throughout the report.
func EstimateTokens(s string) int {
	if s == "" {
		return 0
	}
	return (len(s) + 3) / 4
}

// ContextReport builds the breakdown the next turn of sess would send.
// backend is the provider key ("openrouter", "claude", ...), for labels only.
func (a *Agent) ContextReport(sess *session.Session, backend string) (ContextReport, error) {
	_, model, _ := a.cfg()
	cc := a.Claude()
	rep := ContextReport{Backend: backend, Model: model, Measured: int(a.lastPrompt.Load())}
	if rep.Measured == 0 && cc != nil {
		sid, _ := sess.Claude()
		rep.Measured = transcriptContext(sid)
	}

	// System prompt, split into the blocks it is assembled from (RunPrompt).
	sys := ContextSection{Key: "system", Label: "System prompt"}
	mem := ContextSection{Key: "memory", Label: "Memory files"}
	schemas := a.toolSchemas()
	toolLabel := "Tools"
	switch {
	case cc != nil && cc.Loc:
		p, err := tools.LocPrompt(a.Root())
		if err != nil {
			p = "(loc prompt unavailable: " + err.Error() + ")"
		}
		sys.Items = append(sys.Items,
			ContextItem{ID: "system:loc", Label: "loc prompt", Content: p},
			ContextItem{ID: "system:status", Label: "Status-block guide", Content: statusGuide})
		schemas = a.locSchemas(tools.JSTool{Marks: a.marks()})
		toolLabel = "MCP tools"
	default:
		base := a.System
		label := "Built-in prompt"
		if base == "" {
			base = defaultSystem
		} else {
			label = "Custom system prompt"
		}
		sys.Items = append(sys.Items, ContextItem{ID: "system:base", Label: label, Content: base})
		if cc != nil {
			sys.Items = append(sys.Items, ContextItem{ID: "system:mcp-note", Label: "MCP tool note", Content: strings.TrimSpace(claudeToolNote)})
			toolLabel = "MCP tools"
		}
	}
	// The global instruction file rides on every backend; loc skips it only
	// with --loc-no-instructions.
	if f := a.Instructions; f != nil && !(cc != nil && cc.Loc && LocIgnoreInstructions) {
		if block := f.Block(); block != "" {
			mem.Items = append(mem.Items, ContextItem{ID: "memory:0", Label: f.Path, Detail: "global instructions", Content: block})
		}
	}

	tl := ContextSection{Key: "tools", Label: toolLabel}
	for _, s := range schemas {
		b, _ := json.MarshalIndent(s, "", "  ")
		tl.Items = append(tl.Items, ContextItem{
			ID: "tool:" + s.Function.Name, Label: s.Function.Name,
			Detail: firstLine(s.Function.Description), Content: string(b),
		})
	}

	msgs := ContextSection{Key: "messages", Label: "Messages"}
	for i, m := range sess.SnapshotForModel() {
		msgs.Items = append(msgs.Items, messageItem(i, m))
	}
	if cc != nil {
		msgs.Note = "Claude Code keeps its own copy of the conversation and adds its own prompt; these counts are blocks' view of it."
		rep.Note = "Claude Code adds its own system prompt and may compact on its own; the totals here cover what blocks sends."
	}

	for _, sec := range []*ContextSection{&sys, &tl, &msgs, &mem} {
		for i := range sec.Items {
			if it := &sec.Items[i]; it.Tokens == 0 {
				it.Tokens = EstimateTokens(it.Content)
			}
		}
	}
	if cc != nil && countExact {
		exactCounts(cc.Token, model, &sys, &tl, &msgs, &mem)
	}
	for _, sec := range []*ContextSection{&sys, &tl, &msgs, &mem} {
		sec.Exact = len(sec.Items) > 0
		for i := range sec.Items {
			it := &sec.Items[i]
			sec.Tokens += it.Tokens
			sec.Exact = sec.Exact && it.Exact
		}
		sec.Tokens += sec.extra
		if len(sec.Items) > 0 {
			rep.Sections = append(rep.Sections, *sec)
			rep.Total += sec.Tokens
		}
	}
	return rep, nil
}

// ContextItemContent returns one item of the report with its exact content.
func (a *Agent) ContextItemContent(sess *session.Session, backend, id string) (ContextItem, bool) {
	rep, err := a.ContextReport(sess, backend)
	if err != nil {
		return ContextItem{}, false
	}
	for _, sec := range rep.Sections {
		for _, it := range sec.Items {
			if it.ID == id {
				return it, true
			}
		}
	}
	return ContextItem{}, false
}

// StripContent drops item bodies, for the list response.
func (r *ContextReport) StripContent() {
	for i := range r.Sections {
		for j := range r.Sections[i].Items {
			r.Sections[i].Items[j].Content = ""
		}
	}
}

// messageItem renders one transcript message the way the model receives it.
func messageItem(i int, m session.Message) ContextItem {
	var b strings.Builder
	label := string(m.Role)
	switch m.Role {
	case session.RoleTool:
		label = "tool result"
		if m.Name != "" {
			label += " · " + m.Name
		}
	case session.RoleAssistant:
		if len(m.ToolCalls) > 0 && strings.TrimSpace(m.Content) == "" {
			names := make([]string, 0, len(m.ToolCalls))
			for _, c := range m.ToolCalls {
				names = append(names, c.Function.Name)
			}
			label = "assistant · " + strings.Join(names, ", ")
		}
	}
	if m.Pruned != "" {
		label = "pruned · " + label
	}
	pruned := m.Pruned != ""
	b.WriteString(m.Content)
	for _, c := range m.ToolCalls {
		pruned = pruned || c.Function.Arguments == session.PrunedArgs
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "→ %s(%s)", c.Function.Name, prettyArgs(c.Function.Arguments))
	}
	tokens := EstimateTokens(b.String())
	if n := len(m.Images); n > 0 {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "[%d image(s), ~%d tokens each, not shown]", n, imageTokens)
		tokens += n * imageTokens
	}
	return ContextItem{
		ID: fmt.Sprintf("msg:%d", i), Label: label,
		Detail: firstLine(m.Content), Tokens: tokens, Content: b.String(), Pruned: pruned, images: len(m.Images),
	}
}

func prettyArgs(s string) string {
	var v any
	if json.Unmarshal([]byte(s), &v) != nil {
		return s
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return s
	}
	return string(b)
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if r := []rune(s); len(r) > 90 {
		s = string(r[:90]) + "…"
	}
	return s
}
