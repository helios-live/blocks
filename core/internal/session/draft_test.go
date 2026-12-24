package session

import "testing"

func TestInterruptedTurnSurvivesReload(t *testing.T) {
	dir := t.TempDir()
	s := New("/tmp/a")
	s.Append(Message{Role: RoleUser, Content: "go"})
	s.DraftText("Looking")
	s.DraftCall("cc_1", "bash", "{}")
	s.DraftResult("cc_1", "ok", 5)
	s.DraftCall("cc_2", "bash", "{}")
	s.DraftOutputChunk("cc_2", "half\n")
	s.SetQueued([]Prompt{{Text: "also this"}})
	if err := s.Save(dir); err != nil {
		t.Fatal(err)
	}
	got, err := Load(dir, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Settle() {
		t.Fatal("Settle reported no change")
	}
	want := []Message{
		{Role: RoleUser, Content: "go"},
		{Role: RoleAssistant, Content: "Looking"},
		{Role: RoleTool, Content: "ok"},
		{Role: RoleTool, Content: "half\n" + interruptedNote},
		{Role: RoleUser, Content: "also this"},
	}
	if len(got.Messages) != len(want) {
		t.Fatalf("messages = %+v", got.Messages)
	}
	for i, w := range want {
		if m := got.Messages[i]; m.Role != w.Role || m.Content != w.Content {
			t.Errorf("message %d = %s %q, want %s %q", i, m.Role, m.Content, w.Role, w.Content)
		}
	}
	calls := got.Messages[1].ToolCalls
	if len(calls) != 2 || calls[0].ID != got.Messages[2].ToolCallID || calls[1].ID != got.Messages[3].ToolCallID {
		t.Errorf("calls and results do not match: %+v", got.Messages)
	}
	if got.Settle() {
		t.Error("a second Settle changed the session")
	}
}

func TestSettleAnswersCommittedCalls(t *testing.T) {
	s := New("/tmp/a")
	s.Append(Message{Role: RoleUser, Content: "go"})
	s.DraftText("streamed")
	s.Append(Message{Role: RoleAssistant, Content: "streamed", ToolCalls: []ToolCall{{ID: "a"}, {ID: "b"}}})
	s.DraftCall("a", "bash", "{}")
	s.DraftResult("a", "done", 1)
	s.Append(Message{Role: RoleTool, ToolCallID: "a", Content: "done"})
	s.DraftCall("b", "bash", "{}")
	s.Settle()
	if len(s.Messages) != 4 || s.Messages[3].ToolCallID != "b" || s.Messages[3].Content != interruptedNote {
		t.Fatalf("messages = %+v", s.Messages)
	}
}
