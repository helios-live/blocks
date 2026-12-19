package session

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSaveLoadList(t *testing.T) {
	dir := t.TempDir()

	a := New("/tmp/a")
	a.Append(Message{Role: RoleUser, Content: "hello"})
	a.Append(Message{Role: RoleAssistant, Content: "hi there"})
	if err := a.Save(dir); err != nil {
		t.Fatalf("save: %v", err)
	}

	if info, err := os.Stat(filepath.Join(dir, a.ID+".json")); err != nil {
		t.Fatalf("stat: %v", err)
	} else if info.Mode().Perm() != 0o600 {
		t.Fatalf("session file perm = %o, want 600", info.Mode().Perm())
	}

	got, err := Load(dir, a.ID)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got.Root != "/tmp/a" || len(got.Messages) != 2 || got.Messages[1].Content != "hi there" {
		t.Fatalf("roundtrip mismatch: %+v", got)
	}
	if got.AllowSession == nil {
		t.Fatal("AllowSession should be non-nil after Load")
	}

	time.Sleep(2 * time.Millisecond)
	b := New("/tmp/b")
	b.Append(Message{Role: RoleUser, Content: "second"})
	if err := b.Save(dir); err != nil {
		t.Fatalf("save b: %v", err)
	}

	list := List(dir)
	if len(list) != 2 {
		t.Fatalf("list len = %d, want 2", len(list))
	}
	if list[0].ID != b.ID {
		t.Fatalf("list not newest-first: got %s, want %s", list[0].ID, b.ID)
	}
	if list[0].Root != "/tmp/b" || list[0].Messages != 1 {
		t.Fatalf("meta mismatch: %+v", list[0])
	}
}

func TestLoadMissing(t *testing.T) {
	if _, err := Load(t.TempDir(), "nope"); err == nil {
		t.Fatal("expected error loading missing session")
	}
}

func TestListSkipsCorrupt(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "bad.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	good := New("/tmp/good")
	if err := good.Save(dir); err != nil {
		t.Fatal(err)
	}
	list := List(dir)
	if len(list) != 1 || list[0].ID != good.ID {
		t.Fatalf("expected only good session, got %+v", list)
	}
}

func TestSetTodosValidation(t *testing.T) {
	s := New("/tmp/t")
	s.SetTodos([]Todo{
		{Content: "  keep me  ", Status: TodoInProgress, ActiveForm: " working "},
		{Content: "", Status: TodoPending},                 // dropped: empty content
		{Content: "second active", Status: TodoInProgress}, // demoted to pending
		{Content: "weird", Status: "bogus"},                // defaults to pending
	})
	got := s.TodosSnapshot()
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3: %+v", len(got), got)
	}
	if got[0].Content != "keep me" || got[0].ActiveForm != "working" || got[0].Status != TodoInProgress {
		t.Fatalf("item 0 mismatch: %+v", got[0])
	}
	if got[1].Status != TodoPending {
		t.Fatalf("only one in_progress allowed; got %q", got[1].Status)
	}
	if got[2].Status != TodoPending {
		t.Fatalf("unknown status should default to pending; got %q", got[2].Status)
	}
}

func TestSetTodosCaps(t *testing.T) {
	s := New("/tmp/t")
	items := make([]Todo, 0, maxTodos+10)
	for i := 0; i < maxTodos+10; i++ {
		items = append(items, Todo{Content: "task", Status: TodoPending})
	}
	s.SetTodos(items)
	if n := len(s.TodosSnapshot()); n != maxTodos {
		t.Fatalf("len = %d, want cap %d", n, maxTodos)
	}
}

func TestSetTodosClears(t *testing.T) {
	s := New("/tmp/t")
	s.SetTodos([]Todo{{Content: "a", Status: TodoPending}})
	s.SetTodos(nil)
	if n := len(s.TodosSnapshot()); n != 0 {
		t.Fatalf("expected cleared list, got %d", n)
	}
}

func TestTodosPersistRoundtrip(t *testing.T) {
	dir := t.TempDir()
	a := New("/tmp/a")
	a.SetTodos([]Todo{{Content: "write tests", Status: TodoInProgress, ActiveForm: "Writing tests"}})
	if err := a.Save(dir); err != nil {
		t.Fatalf("save: %v", err)
	}
	got, err := Load(dir, a.ID)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	todos := got.TodosSnapshot()
	if len(todos) != 1 || todos[0].Content != "write tests" || todos[0].Status != TodoInProgress {
		t.Fatalf("todo roundtrip mismatch: %+v", todos)
	}
}

func TestLLMPersistRoundtrip(t *testing.T) {
	dir := t.TempDir()

	// A fresh session has no pinned choice (the server fills this in).
	a := New("/tmp/a")
	if a.CurrentLLM() != nil {
		t.Fatal("new session should have no LLM choice yet")
	}

	reason := "/no_think"
	a.SetLLM(&LLM{Provider: "local", LocalChatModel: "qwen3:8b", LocalReason: &reason})
	if err := a.Save(dir); err != nil {
		t.Fatalf("save: %v", err)
	}
	got, err := Load(dir, a.ID)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	llm := got.CurrentLLM()
	if llm == nil || llm.Provider != "local" || llm.LocalChatModel != "qwen3:8b" {
		t.Fatalf("llm roundtrip mismatch: %+v", llm)
	}
	if llm.LocalReason == nil || *llm.LocalReason != "/no_think" {
		t.Fatalf("local reason mismatch: %+v", llm.LocalReason)
	}

	// CurrentLLM must return a copy: mutating it must not touch the session.
	*llm.LocalReason = "changed"
	if again := got.CurrentLLM(); again.LocalReason == nil || *again.LocalReason != "/no_think" {
		t.Fatalf("CurrentLLM leaked internal state: %+v", again.LocalReason)
	}

	// A cleared reasoning switch is distinct from one that was never set.
	empty := ""
	b := New("/tmp/b")
	b.SetLLM(&LLM{Provider: "local", LocalReason: &empty})
	if b.CurrentLLM().LocalReason == nil || *b.CurrentLLM().LocalReason != "" {
		t.Fatal("explicitly cleared reasoning switch was lost")
	}
}

// Reasoning is display state: the model-facing snapshot drops it, while the
// stored transcript keeps it so a reload still shows the thinking.
func TestSnapshotForModelStripsReasoning(t *testing.T) {
	s := New("/tmp/a")
	s.Append(Message{Role: RoleUser, Content: "hi"})
	s.Append(Message{Role: RoleAssistant, Content: "42", Reasoning: "hmm"})

	for i, m := range s.SnapshotForModel() {
		if m.Reasoning != "" {
			t.Fatalf("message %d kept reasoning: %+v", i, m)
		}
	}
	// The rest of the message survives untouched.
	model := s.SnapshotForModel()
	if model[1].Role != RoleAssistant || model[1].Content != "42" {
		t.Fatalf("assistant message mangled: %+v", model[1])
	}

	// Clearing must not reach back into the session.
	if got := s.Snapshot()[1].Reasoning; got != "hmm" {
		t.Fatalf("SnapshotForModel mutated the stored transcript: %q", got)
	}
}
