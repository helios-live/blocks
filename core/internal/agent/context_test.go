package agent

import (
	"strings"
	"testing"

	"github.com/helios-live/blocks/core/internal/claudecode"
	"github.com/helios-live/blocks/core/internal/governor"
	"github.com/helios-live/blocks/core/internal/provider"
	"github.com/helios-live/blocks/core/internal/session"
	"github.com/helios-live/blocks/core/internal/tools"
)

func TestContextReport(t *testing.T) {
	a := &Agent{
		Tools:        tools.NewRegistry(),
		Instructions: &InstructionFile{Path: "/home/u/.claude/CLAUDE.md", Text: "be brief"},
	}
	a.Configure(provider.NewClient("http://x", "k"), "m", &governor.Governor{Root: t.TempDir()})
	sess := session.New(t.TempDir())
	sess.Append(session.Message{Role: session.RoleUser, Content: "hello there", Images: []session.Image{{MediaType: "image/png", Data: "AA"}}})
	sess.Append(session.Message{Role: session.RoleAssistant, ToolCalls: []session.ToolCall{{ID: "1", Function: session.ToolCallFunc{Name: "read", Arguments: `{"path":"a.go"}`}}}})
	sess.Append(session.Message{Role: session.RoleTool, Name: "read", ToolCallID: "1", Content: "package a"})
	sess.Append(session.Message{Role: session.RoleAssistant, Content: "done", Reasoning: "secret thoughts"})

	rep, err := a.ContextReport(sess, "openrouter")
	if err != nil {
		t.Fatal(err)
	}
	secs := map[string]ContextSection{}
	sum := 0
	for _, s := range rep.Sections {
		secs[s.Key] = s
		sum += s.Tokens
		n := 0
		for _, it := range s.Items {
			n += it.Tokens
		}
		if n != s.Tokens {
			t.Errorf("%s: items sum %d, section says %d", s.Key, n, s.Tokens)
		}
	}
	if sum != rep.Total {
		t.Errorf("total %d, sections sum %d", rep.Total, sum)
	}
	for _, k := range []string{"system", "tools", "messages", "memory"} {
		if _, ok := secs[k]; !ok {
			t.Fatalf("missing section %q", k)
		}
	}
	if got := len(secs["tools"].Items); got != len(a.toolSchemas()) {
		t.Errorf("tools: %d items, want %d", got, len(a.toolSchemas()))
	}
	m := secs["messages"].Items
	if len(m) != 4 {
		t.Fatalf("messages: %d", len(m))
	}
	if m[0].Tokens < imageTokens {
		t.Errorf("image not counted: %d", m[0].Tokens)
	}
	if m[1].Label != "assistant · read" {
		t.Errorf("label %q", m[1].Label)
	}

	it, ok := a.ContextItemContent(sess, "openrouter", "msg:3")
	if !ok || it.Content != "done" {
		t.Errorf("msg:3 = %+v, %v (reasoning must not be counted)", it, ok)
	}
	it, ok = a.ContextItemContent(sess, "openrouter", "memory:0")
	if !ok || !strings.Contains(it.Content, "be brief") {
		t.Errorf("memory:0 = %+v", it)
	}
	if it, ok := a.ContextItemContent(sess, "openrouter", "system:base"); !ok || it.Content != defaultSystem {
		t.Errorf("system:base wrong")
	}
	rep.StripContent()
	for _, s := range rep.Sections {
		for _, it := range s.Items {
			if it.Content != "" {
				t.Fatalf("content not stripped: %s", it.ID)
			}
		}
	}
}

func TestContextReportClaudeLabelsMCP(t *testing.T) {
	a := &Agent{Tools: tools.NewRegistry()}
	a.SetClaude(&claudecode.Runner{})
	rep, _ := a.ContextReport(session.New(t.TempDir()), "claude")
	var found bool
	for _, s := range rep.Sections {
		if s.Key == "tools" && s.Label == "MCP tools" {
			found = true
		}
	}
	if !found || rep.Note == "" {
		t.Errorf("claude report: %+v", rep)
	}
}
