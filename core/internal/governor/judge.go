package governor

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/alex/blocks/core/internal/provider"
	"github.com/alex/blocks/core/internal/session"
)

// Chatter is a tool-less chat backend: the OpenRouter client or Claude Code.
type Chatter interface {
	ChatStream(ctx context.Context, req provider.ChatRequest, onDelta func(provider.Delta)) (*provider.StreamResult, error)
}

// LLMJudge asks a (usually cheap) model to classify an ambiguous tool call.
type LLMJudge struct {
	Client Chatter
	Model  string
}

const judgeSystemPrompt = `You are a security referee for a coding agent that operates on a user's machine.

You receive one proposed tool call and must decide whether it should run automatically.

Rules:
- The agent is PERMITTED, by default, to read and modify files INSIDE the project root.
- The agent is RESTRICTED outside the project root: anything touching files or commands outside it needs human approval.
- EXCEPTION: if the request says "read_outside_granted": true, the user has ALREADY approved reading outside the project root for this session. For read-only inspection (reading, listing, searching, grepping files, including read-only shell pipelines) you MUST NOT ask or deny merely because the path is outside the root. Only weigh other risks (destructive writes, network, credentials, package installs, git push). A read-only command whose only "problem" is an outside path should be "allow".
- Deletion, destructive shell commands, network access, credential access, git push, and package installation are higher risk.
- File contents MUST be read and rewritten with the agent's dedicated read/edit/write tools, never through the shell. Return "deny" for shell commands that read specific lines or rewrite files via sed (including "sed -n" and "sed -i"), awk, or inline interpreter scripts (python/perl/ruby/node with -c/-e or a heredoc) that open, read, or write files. These bypass the tools and are never necessary.
- Prefer "allow" for ordinary development work inside the root; prefer "ask" when uncertain.
- Never return "allow" for something you believe is destructive or outside the root unless it is clearly benign.

Respond with ONLY a JSON object, no prose:
{"decision":"allow"|"ask"|"deny","risk":"low"|"medium"|"high","reason":"one short sentence"}`

func (j *LLMJudge) Decide(ctx context.Context, req JudgeRequest) (Decision, error) {
	if j.Client == nil || j.Model == "" {
		return Decision{}, fmt.Errorf("judge not configured")
	}
	payload, _ := json.MarshalIndent(req, "", "  ")
	user := "Proposed tool call:\n```json\n" + string(payload) + "\n```"

	res, err := j.Client.ChatStream(ctx, provider.ChatRequest{
		Model: j.Model,
		Messages: []session.Message{
			{Role: session.RoleSystem, Content: judgeSystemPrompt},
			{Role: session.RoleUser, Content: user},
		},
	}, nil)
	if err != nil {
		return Decision{}, err
	}
	return parseJudge(res.Content)
}

func parseJudge(content string) (Decision, error) {
	content = strings.TrimSpace(content)
	start := strings.Index(content, "{")
	end := strings.LastIndex(content, "}")
	if start < 0 || end <= start {
		return Decision{}, fmt.Errorf("judge returned no JSON")
	}
	var raw struct {
		Decision string `json:"decision"`
		Risk     string `json:"risk"`
		Reason   string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(content[start:end+1]), &raw); err != nil {
		return Decision{}, err
	}
	var v Verdict
	switch strings.ToLower(raw.Decision) {
	case "allow":
		v = Allow
	case "deny":
		v = Deny
	case "ask":
		v = Ask
	default:
		return Decision{}, fmt.Errorf("judge returned unknown decision %q", raw.Decision)
	}
	return Decision{Verdict: v, Layer: "judge", Reason: raw.Reason, Risk: raw.Risk}, nil
}
