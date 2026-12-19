package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// Limits on an ask_user question. Two options is the least that is still a
// choice; more than six stops being a quick decision for the user.
const (
	askMinOptions   = 2
	askMaxOptions   = 6
	askMaxQuestions = 4
)

// AskOption is one choice offered to the user.
type AskOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// Question is what the model asks the user: a prompt and a short list of
// options. The UI always lets the user type their own answer instead.
type Question struct {
	Question    string      `json:"question"`
	Header      string      `json:"header,omitempty"`
	Options     []AskOption `json:"options"`
	MultiSelect bool        `json:"multi_select,omitempty"`
}

// Answer is the user's reply to a Question. Choices holds the labels picked;
// Text is a free-form answer or note. Dismissed means the user skipped it.
type Answer struct {
	Choices   []string `json:"choices,omitempty"`
	Text      string   `json:"text,omitempty"`
	Dismissed bool     `json:"dismissed,omitempty"`
}

// Asker shows questions to the user and blocks until they answer or ctx ends.
// It returns one Answer per question, in order; a nil or short slice means the
// missing questions were skipped.
type Asker func(ctx context.Context, qs []Question) ([]Answer, error)

type askerKey struct{}

// WithAsker returns a context whose ask_user call reaches the user through a.
func WithAsker(ctx context.Context, a Asker) context.Context {
	return context.WithValue(ctx, askerKey{}, a)
}

func askerFrom(ctx context.Context) Asker {
	a, _ := ctx.Value(askerKey{}).(Asker)
	return a
}

// AskTool lets the model pause and ask the user to pick between options when it
// needs guidance: an ambiguous request, a design choice, or a tradeoff the user
// should make. It touches nothing on disk.
type AskTool struct{}

func (AskTool) Name() string { return "ask_user" }
func (AskTool) Description() string {
	return "Ask the user one or more multiple-choice questions and wait for the answers. Use it when you need guidance you cannot work out yourself: an ambiguous request, a choice between real alternatives (approach, library, scope), or a tradeoff only the user can decide. Send 1-4 related questions in one call rather than asking one after another. Each question is single choice by default (the user picks exactly one option); set multi_select when several options can apply together (e.g. which parts to include). Offer 2-6 short, distinct options per question, put the one you recommend first with \"(Recommended)\" at the end of its label, and use description for the consequence of each. The user can always type their own answer instead, so do not add an \"Other\" option. Do not use it for permission to run tools (approval is handled separately) or for questions you can answer by reading the code."
}

const askQuestionSchema = `{
	"type":"object",
	"properties":{
		"question":{"type":"string","description":"The question, complete and specific, ending with a question mark."},
		"header":{"type":"string","description":"Very short topic label shown above the question, e.g. \"Auth method\" (max ~16 chars)."},
		"options":{
			"type":"array",
			"minItems":2,
			"maxItems":6,
			"description":"2-6 distinct choices.",
			"items":{
				"type":"object",
				"properties":{
					"label":{"type":"string","description":"The choice itself, 1-5 words."},
					"description":{"type":"string","description":"What this choice means or implies."}
				},
				"required":["label"]
			}
		},
		"multi_select":{"type":"boolean","description":"false (default): single choice, the user picks one option. true: the user may pick several."}
	},
	"required":["question","options"]
}`

func (AskTool) Schema() json.RawMessage {
	return mustSchema(`{
		"type":"object",
		"properties":{
			"questions":{
				"type":"array",
				"minItems":1,
				"maxItems":4,
				"description":"1-4 questions, shown together; each can be single or multiple choice.",
				"items":` + askQuestionSchema + `
			}
		},
		"required":["questions"]
	}`)
}

// ParseQuestions decodes ask_user arguments. Besides the documented
// {"questions":[...]} form it accepts a single bare question, which models
// sometimes send.
func ParseQuestions(args json.RawMessage) ([]Question, error) {
	var a struct {
		Questions []Question `json:"questions"`
		Question
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	qs := a.Questions
	if len(qs) == 0 && (a.Question.Question != "" || len(a.Options) > 0) {
		qs = []Question{a.Question}
	}
	if len(qs) == 0 {
		return nil, fmt.Errorf("give at least one question")
	}
	if len(qs) > askMaxQuestions {
		return nil, fmt.Errorf("ask at most %d questions at once (got %d)", askMaxQuestions, len(qs))
	}
	for i := range qs {
		if err := qs[i].Validate(); err != nil {
			if len(qs) == 1 {
				return nil, err
			}
			return nil, fmt.Errorf("question %d: %w", i+1, err)
		}
	}
	return qs, nil
}

// Validate normalises q in place and reports why it cannot be shown.
func (q *Question) Validate() error {
	q.Question = strings.TrimSpace(q.Question)
	q.Header = strings.TrimSpace(q.Header)
	if q.Question == "" {
		return fmt.Errorf("question is required")
	}
	seen := map[string]bool{}
	opts := q.Options[:0]
	for _, o := range q.Options {
		o.Label = strings.TrimSpace(o.Label)
		o.Description = strings.TrimSpace(o.Description)
		if o.Label == "" {
			continue
		}
		key := strings.ToLower(o.Label)
		if seen[key] {
			return fmt.Errorf("duplicate option %q", o.Label)
		}
		seen[key] = true
		opts = append(opts, o)
	}
	q.Options = opts
	if len(opts) < askMinOptions || len(opts) > askMaxOptions {
		return fmt.Errorf("give between %d and %d options with non-empty labels (got %d)", askMinOptions, askMaxOptions, len(opts))
	}
	return nil
}

func (AskTool) Run(ctx context.Context, root string, args json.RawMessage) Result {
	qs, err := ParseQuestions(args)
	if err != nil {
		return Result{Output: err.Error(), Error: true}
	}
	ask := askerFrom(ctx)
	if ask == nil {
		return Result{Output: "no user is available to answer questions here; make a sensible choice yourself and say which one you made", Error: true}
	}
	answers, err := ask(ctx, qs)
	if err != nil {
		return Result{Output: "question not answered: " + err.Error(), Error: true}
	}
	return Result{Output: FormatAnswers(qs, answers)}
}

const dismissedAll = "The user dismissed the question without answering. Use your best judgement, and say which choice you made."

// answerParts extracts the valid picks and the trimmed free text of a.
func answerParts(q Question, a Answer) (picked []string, text string) {
	if a.Dismissed {
		return nil, ""
	}
	valid := map[string]bool{}
	for _, o := range q.Options {
		valid[o.Label] = true
	}
	for _, c := range a.Choices {
		if valid[c] {
			picked = append(picked, c)
		}
	}
	if !q.MultiSelect && len(picked) > 1 {
		picked = picked[:1]
	}
	return picked, strings.TrimSpace(a.Text)
}

// FormatAnswer renders the user's reply to one question for the model.
func FormatAnswer(q Question, a Answer) string {
	picked, text := answerParts(q, a)
	switch {
	case len(picked) == 0 && text == "":
		return dismissedAll
	case len(picked) == 0:
		return "The user answered in their own words: " + text
	}
	s := "The user chose: " + strings.Join(picked, "; ")
	if text != "" {
		s += "\nTheir note: " + text
	}
	return s
}

// FormatAnswers renders the replies to a set of questions. A single question
// reads exactly like FormatAnswer; several are listed one per question.
func FormatAnswers(qs []Question, as []Answer) string {
	at := func(i int) Answer {
		if i < len(as) {
			return as[i]
		}
		return Answer{Dismissed: true}
	}
	if len(qs) == 1 {
		return FormatAnswer(qs[0], at(0))
	}
	var b strings.Builder
	answered := 0
	for i, q := range qs {
		picked, text := answerParts(q, at(i))
		fmt.Fprintf(&b, "\n%d. %s\n   ", i+1, q.Question)
		switch {
		case len(picked) == 0 && text == "":
			b.WriteString("(skipped: use your best judgement)")
			continue
		case len(picked) == 0:
			b.WriteString("Answered in their own words: " + text)
		default:
			b.WriteString("Chose: " + strings.Join(picked, "; "))
			if text != "" {
				b.WriteString(" (note: " + text + ")")
			}
		}
		answered++
	}
	if answered == 0 {
		return "The user dismissed the questions without answering. Use your best judgement, and say which choices you made."
	}
	return "The user answered:" + b.String()
}
