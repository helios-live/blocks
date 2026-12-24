package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/helios-live/blocks/core/internal/agent"
	"github.com/helios-live/blocks/core/internal/session"
)

// RunSpec is a scripted session: Prompts are sent one after another, each once
// the turn before it has ended.
type RunSpec struct {
	Root    string
	Window  int     // context window to assume, 0 for the model's own
	Out     string  // folder for turns.jsonl and the session file
	Usage   bool    // record the Claude plan's usage along the way
	MaxPct  float64 // with Usage: stop once the 5-hour limit is this full
	Prompts []string
}

// Directives, given in place of a prompt.
const (
	runNew   = "@new"    // go on in a new session
	runPause = "@pause " // wait, e.g. "@pause 65m"
)

// usageSettle is how long the plan's usage gets to catch up with the last call.
const usageSettle = time.Minute

// RunPrune is one prune of a scripted turn.
type RunPrune struct {
	Count   int     `json:"count"`
	Freed   int     `json:"freed"`
	TokIn   int     `json:"tok_in"`
	TokOut  int     `json:"tok_out"`
	Cost    float64 `json:"cost"`
	Seconds float64 `json:"seconds"`
	Error   string  `json:"error,omitempty"`
}

// RunTurn is what one scripted turn did and used.
type RunTurn struct {
	Turn     int        `json:"turn"`
	Prompt   string     `json:"prompt"`
	Answer   string     `json:"answer"`
	Error    string     `json:"error,omitempty"`
	Seconds  float64    `json:"seconds"`
	Calls    int        `json:"calls"` // model calls
	Tools    int        `json:"tools"`
	Refused  int        `json:"refused"` // tool calls that needed an approval
	Recalls  []string   `json:"recalls,omitempty"`
	TokIn    int        `json:"tok_in"`
	TokOut   int        `json:"tok_out"`
	TokRead  int        `json:"tok_read"`  // of TokIn, from the prompt cache
	TokWrite int        `json:"tok_write"` // of TokIn, written to it
	Context  int        `json:"context"`   // prompt size of the last model call
	Cost     float64    `json:"cost"`
	Prunes   []RunPrune `json:"prunes,omitempty"`
	Session  int        `json:"session"`         // 1 for the first, one more after each @new
	Usage    *Usage     `json:"usage,omitempty"` // read after the turn, at most once a minute
}

// Run plays spec in a session of its own. The session is saved under spec.Out,
// not among the user's, and nobody is asked for approvals: calls that need one
// are refused.
func (s *Server) Run(ctx context.Context, spec RunSpec) error {
	out, err := filepath.Abs(spec.Out)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(out, 0o700); err != nil {
		return err
	}
	configDirOverride = out // the user's settings are already loaded
	f, err := os.Create(filepath.Join(out, "turns.jsonl"))
	if err != nil {
		return err
	}
	defer f.Close()

	open := func() *sessionState {
		sess := session.New(spec.Root)
		st := s.register(sess)
		st.agent.NoEscalation = true
		st.openTool.Open = nil // no app to show another session in
		if spec.Window > 0 {
			st.agent.Window = func(context.Context) int { return spec.Window }
		}
		llm := sess.CurrentLLM()
		fmt.Printf("session %s, provider %s, claude model %s\n", sess.ID, llm.Provider, llm.ClaudeChatModel)
		return st
	}
	st := open()
	defer func() { st.shutdown() }()

	var lastUsage time.Time
	full := func(u *Usage) error {
		if spec.MaxPct > 0 && u.FiveHour != nil && u.FiveHour.Pct >= spec.MaxPct {
			return fmt.Errorf("stopped: the 5-hour limit is %.1f%% used", u.FiveHour.Pct)
		}
		return nil
	}
	mark := func(label string) error { // a reading that must succeed
		if !spec.Usage {
			return nil
		}
		if err := runWait(ctx, usageSettle); err != nil {
			return err
		}
		u, err := usageNow(ctx)
		if err != nil {
			return err
		}
		lastUsage = time.Now()
		fmt.Printf("usage %s: %s\n", label, u)
		if err := json.NewEncoder(f).Encode(map[string]any{"mark": label, "usage": u}); err != nil || label == "end" {
			return err
		}
		return full(u)
	}
	if err := mark("start"); err != nil {
		return err
	}

	failed, turn, nth := 0, 0, 1
	for _, text := range spec.Prompts {
		if text == runNew {
			st.shutdown()
			st = open()
			nth++
			continue
		}
		if d, ok := strings.CutPrefix(text, runPause); ok {
			wait, err := time.ParseDuration(d)
			if err != nil {
				return err
			}
			if err := mark("pause"); err != nil {
				return err
			}
			fmt.Printf("paused for %s\n", wait)
			if err := runWait(ctx, wait); err != nil {
				return err
			}
			if err := mark("resume"); err != nil {
				return err
			}
			continue
		}
		turn++
		t := s.runScripted(ctx, st, text)
		t.Turn, t.Session = turn, nth
		used := ""
		if spec.Usage && time.Since(lastUsage) >= usageEvery {
			lastUsage = time.Now()
			if u, err := fetchUsage(ctx); err == nil {
				t.Usage = u
				used = ", " + u.String()
			}
		}
		if err := json.NewEncoder(f).Encode(t); err != nil {
			return err
		}
		fmt.Printf("turn %d: %.0fs, context %d, $%.3f, prunes %d, recalls %d%s %s\n",
			t.Turn, t.Seconds, t.Context, t.Cost, len(t.Prunes), len(t.Recalls), used, t.Error)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if t.Usage != nil {
			if err := full(t.Usage); err != nil {
				return err
			}
		}
		if t.Error == "" {
			failed = 0
		} else if failed++; failed == 2 {
			return fmt.Errorf("two turns in a row failed: %s", t.Error)
		}
	}
	return mark("end")
}

// runWait sleeps for d, or until ctx ends.
func runWait(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// usageNow reads the plan's usage, waiting out rate limits a few times.
func usageNow(ctx context.Context) (*Usage, error) {
	for try := 1; ; try++ {
		u, err := fetchUsage(ctx)
		if err == nil || try == 5 {
			return u, err
		}
		wait := usageEvery
		var uw *usageWait
		if errors.As(err, &uw) {
			wait = uw.d
		}
		fmt.Printf("usage: %v, again in %s\n", err, wait)
		if err := runWait(ctx, wait); err != nil {
			return nil, err
		}
	}
}

// String is the 5-hour and weekly use, for the run's log.
func (u *Usage) String() string {
	s := "5h ?"
	if u.FiveHour != nil {
		s = fmt.Sprintf("5h %.2f%% (resets %s)", u.FiveHour.Pct, u.FiveHour.ResetsAt)
	}
	if u.Weekly != nil {
		s += fmt.Sprintf(", week %.2f%%", u.Weekly.Pct)
	}
	return s
}

// runScripted runs one turn to its end and adds up its events.
func (s *Server) runScripted(ctx context.Context, st *sessionState, text string) RunTurn {
	// A background job may have woken the session: let that turn end first.
	for {
		st.mu.Lock()
		if !st.running {
			break
		}
		st.mu.Unlock()
		time.Sleep(200 * time.Millisecond)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	st.running, st.cancel = true, cancel
	st.mu.Unlock()

	t := RunTurn{Prompt: text}
	c := events.register()
	quit, counted := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(counted)
		var pruning time.Time
		drain := func() {
			for {
				ev, ok := c.pop()
				if !ok {
					return
				}
				if ev.Type == "pruning" {
					pruning = time.Now()
				}
				t.add(ev, time.Since(pruning))
			}
		}
		for {
			select {
			case <-c.notify:
				drain()
			case <-quit:
				drain()
				return
			}
		}
	}()

	start := time.Now()
	st.sess.AutoTitle(text)
	err := runTurn(ctx, st, session.Prompt{Text: text})
	seconds := time.Since(start).Seconds()
	close(quit)
	<-counted
	events.unregister(c)
	t.Seconds = seconds
	if err != nil {
		t.Error = err.Error()
	} else {
		t.Answer = st.sess.LastAssistant()
	}
	return t
}

// add counts one event; sincePruning is only meaningful on "pruned".
func (t *RunTurn) add(ev agent.Event, sincePruning time.Duration) {
	switch ev.Type {
	case "usage":
		t.Cost += ev.Cost
		if ev.TokIn > 0 {
			t.Calls++
			t.Context = ev.TokIn
			t.TokIn += ev.TokIn
			t.TokOut += ev.TokOut
			t.TokRead += ev.TokRead
			t.TokWrite += ev.TokWrite
		}
	case "tool_call":
		t.Tools++
		if ev.Tool == "recall" {
			t.Recalls = append(t.Recalls, ev.Args)
		}
	case "audit":
		if ev.Verdict == "ask" || ev.Verdict == "deny" {
			t.Refused++
		}
	case "pruned":
		t.Prunes = append(t.Prunes, RunPrune{
			Count: ev.Count, Freed: ev.Freed, TokIn: ev.TokIn, TokOut: ev.TokOut,
			Cost: ev.Cost, Seconds: sincePruning.Seconds(), Error: ev.Text,
		})
	}
}
