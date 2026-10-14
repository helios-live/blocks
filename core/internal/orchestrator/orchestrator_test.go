package orchestrator

import (
	"sync"
	"testing"
)

func TestSpawnStartsQueued(t *testing.T) {
	m := NewManager("sess1")
	id := m.Spawn("scout", "Explorer", "find the render path")
	s, ok := m.Get(id)
	if !ok {
		t.Fatal("spawned subagent not found")
	}
	if s.State != StateQueued {
		t.Fatalf("want queued, got %q", s.State)
	}
	if s.Section() != SectionCurrent {
		t.Fatalf("queued should be in current, got %q", s.Section())
	}
	if m.SessionID() != "sess1" {
		t.Fatalf("session id not retained")
	}
}

func TestSectionsGroupCorrectly(t *testing.T) {
	cases := []struct {
		state State
		want  Section
	}{
		{StateQueued, SectionCurrent},
		{StateRunning, SectionCurrent},
		{StateWaiting, SectionCurrent},
		{StatePaused, SectionPaused},
		{StateDone, SectionDone},
		{StateFailed, SectionDone},
	}
	for _, c := range cases {
		if got := c.state.Section(); got != c.want {
			t.Errorf("state %q: want section %q, got %q", c.state, c.want, got)
		}
	}
}

func TestPauseThenResumeIsLossless(t *testing.T) {
	m := NewManager("s")
	id := m.Spawn("forge", "Builder", "build it")
	m.SetState(id, StateRunning)

	if !m.Pause(id) {
		t.Fatal("pause of running subagent should succeed")
	}
	if s, _ := m.Get(id); s.State != StatePaused {
		t.Fatalf("want paused, got %q", s.State)
	}
	if cur, paused, done := m.Counts(); cur != 0 || paused != 1 || done != 0 {
		t.Fatalf("counts after pause = %d/%d/%d, want 0/1/0", cur, paused, done)
	}

	if !m.Resume(id) {
		t.Fatal("resume of paused subagent should succeed")
	}
	s, _ := m.Get(id)
	if s.State != StateRunning {
		t.Fatalf("resume should restore running, got %q", s.State)
	}
	if s.StateBeforePause != "" {
		t.Fatalf("pre-pause memory should be cleared, got %q", s.StateBeforePause)
	}
}

func TestResumeRestoresQueuedNotRunning(t *testing.T) {
	m := NewManager("s")
	id := m.Spawn("scribe", "Docs", "write docs") // queued
	m.Pause(id)
	m.Resume(id)
	if s, _ := m.Get(id); s.State != StateQueued {
		t.Fatalf("resume should restore queued, got %q", s.State)
	}
}

func TestPauseRejectsUnknownAndFinished(t *testing.T) {
	m := NewManager("s")
	if m.Pause("nope") {
		t.Fatal("pause of unknown id should fail")
	}
	id := m.Spawn("warden", "Verifier", "audit")
	m.SetState(id, StateDone)
	if m.Pause(id) {
		t.Fatal("pause of a done subagent should fail")
	}
	if m.Resume(id) {
		t.Fatal("resume of a done subagent should fail")
	}
}

func TestSnapshotOrderingStable(t *testing.T) {
	m := NewManager("s")
	a := m.Spawn("a", "", "task a")
	b := m.Spawn("b", "", "task b")
	c := m.Spawn("c", "", "task c")
	m.SetState(a, StateRunning)
	m.SetState(c, StateDone)
	// b stays queued and is paused later; order must remain a, b, c within
	// their sections.
	m.Pause(b)

	snap := m.Snapshot()
	if len(snap.Current) != 1 || snap.Current[0].Name != "a" {
		t.Fatalf("current = %+v, want just a", snap.Current)
	}
	if len(snap.Paused) != 1 || snap.Paused[0].Name != "b" {
		t.Fatalf("paused = %+v, want just b", snap.Paused)
	}
	if len(snap.Done) != 1 || snap.Done[0].Name != "c" {
		t.Fatalf("done = %+v, want just c", snap.Done)
	}
	if len(snap.All) != 3 {
		t.Fatalf("all = %d, want 3", len(snap.All))
	}
	if snap.All[0].Name != "a" || snap.All[1].Name != "b" || snap.All[2].Name != "c" {
		t.Fatalf("all order drifted: %q %q %q", snap.All[0].Name, snap.All[1].Name, snap.All[2].Name)
	}
}

func TestSnapshotSectionsNeverNil(t *testing.T) {
	// The UI iterates these directly, so an empty board must still serialise
	// to [] rather than null.
	m := NewManager("s")
	snap := m.Snapshot()
	if snap.Current == nil || snap.Paused == nil || snap.Done == nil || snap.All == nil {
		t.Fatalf("empty snapshot has nil sections: %+v", snap)
	}
	id := m.Spawn("only", "", "")
	m.SetState(id, StateDone)
	snap = m.Snapshot()
	if snap.Current == nil || snap.Paused == nil {
		t.Fatalf("partially filled snapshot has nil sections: %+v", snap)
	}
}

func TestProgressClamped(t *testing.T) {
	m := NewManager("s")
	id := m.Spawn("x", "", "")
	m.Progress(id, 3, 6)
	if s, _ := m.Get(id); s.Progress() != 0.5 {
		t.Fatalf("progress = %v, want 0.5", s.Progress())
	}
	m.Progress(id, 9, 6)
	if s, _ := m.Get(id); s.Progress() != 1 {
		t.Fatalf("progress should clamp to 1, got %v", s.Progress())
	}
	m.Progress(id, 0, 0)
	if s, _ := m.Get(id); s.Progress() != 0 {
		t.Fatalf("zero total should give 0, got %v", s.Progress())
	}
}

func TestAddTokensAndRemove(t *testing.T) {
	m := NewManager("s")
	id := m.Spawn("x", "", "")
	m.AddTokens(id, 100)
	m.AddTokens(id, 50)
	if m.AddTokens(id, 0) {
		t.Fatal("non-positive token increments should be rejected")
	}
	if s, _ := m.Get(id); s.Tokens != 150 {
		t.Fatalf("tokens = %d, want 150", s.Tokens)
	}
	if !m.Remove(id) {
		t.Fatal("remove should succeed")
	}
	if m.Remove(id) {
		t.Fatal("second remove should fail")
	}
	if _, ok := m.Get(id); ok {
		t.Fatal("removed subagent still resolvable")
	}
	snap := m.Snapshot()
	if len(snap.All) != 0 {
		t.Fatalf("snapshot after remove = %d, want 0", len(snap.All))
	}
}

// The manager is shared by the agent goroutine and the HTTP handlers, so a
// concurrent hammer here is a cheap guard against a lock regression.
func TestConcurrentAccess(t *testing.T) {
	m := NewManager("s")
	ids := make([]string, 20)
	for i := range ids {
		ids[i] = m.Spawn("agent", "role", "task")
	}
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			m.SetState(id, StateRunning)
			m.Progress(id, 1, 4)
			m.AddTokens(id, 10)
			m.Pause(id)
			m.Resume(id)
			m.Snapshot()
			m.Counts()
		}(id)
	}
	wg.Wait()
	if cur, _, _ := m.Counts(); cur != len(ids) {
		t.Fatalf("after churn, current = %d, want %d", cur, len(ids))
	}
}

func TestDismissKeepsOnBoardAndResurfaces(t *testing.T) {
	m := NewManager("s")
	id := m.Spawn("echo", "", "noop")
	m.SetState(id, StateDone)
	if !m.Dismiss(id) {
		t.Fatal("dismiss should find the subagent")
	}
	s, ok := m.Get(id)
	if !ok || !s.Dismissed {
		t.Fatal("dismissed subagent should stay on the board, flagged")
	}
	if len(m.Snapshot().Done) != 1 {
		t.Fatal("dismissed subagent should still be in the done section")
	}
	// A new state change resurfaces it in the inbox.
	m.SetState(id, StateFailed)
	if s, _ := m.Get(id); s.Dismissed {
		t.Fatal("state change should clear dismissed")
	}
	if m.Dismiss("nope") {
		t.Fatal("unknown id should report false")
	}
}

func TestDismissAllClearsOnlyInboxItems(t *testing.T) {
	m := NewManager("s")
	run := m.Spawn("run", "", "")
	m.SetState(run, StateRunning)
	wait := m.Spawn("wait", "", "")
	m.SetState(wait, StateWaiting)
	done := m.Spawn("done", "", "")
	m.SetState(done, StateDone)
	if n := m.DismissAll(); n != 2 {
		t.Fatalf("want 2 dismissed, got %d", n)
	}
	if s, _ := m.Get(run); s.Dismissed {
		t.Fatal("running subagent is not an inbox item and must not be dismissed")
	}
	for _, id := range []string{wait, done} {
		if s, _ := m.Get(id); !s.Dismissed {
			t.Fatalf("%s should be dismissed", s.Name)
		}
	}
}
