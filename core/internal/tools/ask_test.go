package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestAskValidate(t *testing.T) {
	opt := func(l ...string) []AskOption {
		var o []AskOption
		for _, s := range l {
			o = append(o, AskOption{Label: s})
		}
		return o
	}
	cases := []struct {
		name string
		q    Question
		ok   bool
		n    int
	}{
		{"ok", Question{Question: "Which?", Options: opt("A", "B")}, true, 2},
		{"no question", Question{Question: "  ", Options: opt("A", "B")}, false, 0},
		{"one option", Question{Question: "Which?", Options: opt("A")}, false, 0},
		{"blank labels dropped", Question{Question: "Which?", Options: opt("A", " ", "B")}, true, 2},
		{"too many", Question{Question: "Which?", Options: opt("a", "b", "c", "d", "e", "f", "g")}, false, 0},
		{"duplicate", Question{Question: "Which?", Options: opt("A", "a")}, false, 0},
	}
	for _, c := range cases {
		err := c.q.Validate()
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
		if c.ok && len(c.q.Options) != c.n {
			t.Errorf("%s: %d options, want %d", c.name, len(c.q.Options), c.n)
		}
	}
}

func TestFormatAnswer(t *testing.T) {
	q := Question{Question: "Which?", Options: []AskOption{{Label: "Go"}, {Label: "Rust"}}}
	cases := []struct {
		name string
		a    Answer
		want string
	}{
		{"single", Answer{Choices: []string{"Go"}}, "The user chose: Go"},
		{"single keeps one", Answer{Choices: []string{"Go", "Rust"}}, "The user chose: Go"},
		{"note", Answer{Choices: []string{"Rust"}, Text: "fast"}, "Their note: fast"},
		{"other", Answer{Text: "Zig"}, "own words: Zig"},
		{"unknown label ignored", Answer{Choices: []string{"Java"}}, "dismissed"},
		{"dismissed", Answer{Dismissed: true}, "dismissed"},
	}
	for _, c := range cases {
		if got := FormatAnswer(q, c.a); !strings.Contains(got, c.want) {
			t.Errorf("%s: got %q, want it to contain %q", c.name, got, c.want)
		}
	}
	mq := q
	mq.MultiSelect = true
	if got := FormatAnswer(mq, Answer{Choices: []string{"Go", "Rust"}}); got != "The user chose: Go; Rust" {
		t.Errorf("multi: got %q", got)
	}
}

func TestAskToolRun(t *testing.T) {
	args := json.RawMessage(`{"questions":[{"question":"Which?","options":[{"label":"A"},{"label":"B"}]}]}`)
	if res := (AskTool{}).Run(context.Background(), "", args); !res.Error {
		t.Fatalf("without an asker the tool must fail, got %q", res.Output)
	}
	var got []Question
	ctx := WithAsker(context.Background(), func(_ context.Context, qs []Question) ([]Answer, error) {
		got = qs
		return []Answer{{Choices: []string{"B"}}}, nil
	})
	res := (AskTool{}).Run(ctx, "", args)
	if res.Error || res.Output != "The user chose: B" {
		t.Fatalf("got %+v", res)
	}
	if len(got) != 1 || got[0].Question != "Which?" || len(got[0].Options) != 2 {
		t.Fatalf("asker saw %+v", got)
	}
}

func TestParseQuestions(t *testing.T) {
	two := `{"question":"Q?","options":[{"label":"A"},{"label":"B"}]}`
	cases := []struct {
		name string
		args string
		n    int
		ok   bool
	}{
		{"array", `{"questions":[` + two + `]}`, 1, true},
		{"mixed", `{"questions":[` + two + `,{"question":"R?","multi_select":true,"options":[{"label":"x"},{"label":"y"},{"label":"z"}]}]}`, 2, true},
		{"bare question", two, 1, true},
		{"empty", `{}`, 0, false},
		{"too many", `{"questions":[` + two + "," + two + "," + two + "," + two + "," + two + `]}`, 0, false},
		{"bad second", `{"questions":[` + two + `,{"question":"R?","options":[{"label":"x"}]}]}`, 0, false},
	}
	for _, c := range cases {
		qs, err := ParseQuestions(json.RawMessage(c.args))
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
		if c.ok && len(qs) != c.n {
			t.Errorf("%s: %d questions, want %d", c.name, len(qs), c.n)
		}
	}
}

func TestFormatAnswers(t *testing.T) {
	qs := []Question{
		{Question: "Language?", Options: []AskOption{{Label: "Go"}, {Label: "Rust"}}},
		{Question: "Targets?", MultiSelect: true, Options: []AskOption{{Label: "mac"}, {Label: "linux"}, {Label: "win"}}},
		{Question: "Name?", Options: []AskOption{{Label: "a"}, {Label: "b"}}},
	}
	got := FormatAnswers(qs, []Answer{
		{Choices: []string{"Go", "Rust"}}, // single choice keeps only the first
		{Choices: []string{"mac", "linux"}, Text: "arm64 only"},
		{},
	})
	for _, want := range []string{"1. Language?\n   Chose: Go\n", "2. Targets?\n   Chose: mac; linux (note: arm64 only)", "3. Name?\n   (skipped"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Rust") {
		t.Errorf("single choice leaked a second pick:\n%s", got)
	}
	if d := FormatAnswers(qs, nil); !strings.Contains(d, "dismissed") {
		t.Errorf("no answers should read as dismissed, got %q", d)
	}
}
