package session

import (
	"strings"
	"testing"
)

func pruneSession() *Session {
	big := strings.Repeat("x", 2000)
	s := New("/tmp/p")
	s.Append(Message{Role: RoleUser, Content: "first " + big})
	s.Append(Message{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "a", Function: ToolCallFunc{Name: "js", Arguments: `{"code":"` + big + `"}`}}}})
	s.Append(Message{Role: RoleTool, ToolCallID: "a", Name: "js", Content: s.TagResult(big)})
	s.Append(Message{Role: RoleAssistant, Content: "ok"})
	for _, u := range []string{"second", "third"} {
		s.Append(Message{Role: RoleUser, Content: u})
		s.Append(Message{Role: RoleAssistant, Content: big})
	}
	return s
}

func TestPruneKeepsTranscriptAndRecalls(t *testing.T) {
	s := pruneSession()
	s.SetClaude("conv")
	orig := s.Snapshot()
	// 0 is the user's, 5 is in a recent turn: neither may go.
	n, freed := s.Prune(map[int]string{0: "no", 2: "old output", 5: "no"}, 2)
	if n != 1 || freed <= 0 {
		t.Fatalf("pruned %d, freed %d", n, freed)
	}
	if id, up := s.Claude(); id != "" || up != 0 {
		t.Errorf("claude conversation kept: %q %d", id, up)
	}
	sent := s.SnapshotForModel()
	if !strings.Contains(sent[2].Content, "old output") || len(sent[2].Content) > 300 {
		t.Errorf("sent result = %q", sent[2].Content)
	}
	if len(sent[1].ToolCalls[0].Function.Arguments) > 200 {
		t.Error("the call's arguments are still sent")
	}
	if sent[0].Content != orig[0].Content || sent[5].Content != orig[5].Content {
		t.Error("a protected message changed")
	}
	kept := s.Snapshot()
	if kept[2].Content != orig[2].Content || kept[1].ToolCalls[0].Function.Arguments != orig[1].ToolCalls[0].Function.Arguments {
		t.Error("the transcript lost the original")
	}
	if got, ok := s.Recall(2); !ok || !strings.Contains(got, orig[2].Content) {
		t.Error("recall did not return the original")
	}
	if _, ok := s.Recall(0); ok {
		t.Error("recall returned a message that was never pruned")
	}
}

func TestPruneMarkedRefs(t *testing.T) {
	s := pruneSession()
	if got, _ := s.PruneMarkedRefs(); s.HasMarked() || len(got) != 0 {
		t.Fatalf("pruned %v with nothing marked", got)
	}
	s.MarkRefs([]int{1, 99})
	if got, _ := s.PruneMarkedRefs(); len(got) != 1 || got["a"] == "" {
		t.Fatalf("pruned %v, want the result of call a", got)
	}
	if !s.HasPruned() || s.Snapshot()[2].Pruned == "" {
		t.Error("the marked result was not pruned")
	}
}
