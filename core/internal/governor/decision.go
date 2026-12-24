package governor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// DecisionJudge asks a decision model (OpenRouter's Decisions API, e.g.
// TypeSafe's Jev) instead of a chat model: it answers a choice question
// with a probability per option, so "allow" is taken only when the model is
// confident, and there is no JSON to parse out of prose.
type DecisionJudge struct {
	URL   string // default DefaultDecisionsURL
	Key   string // OpenRouter API key
	Model string // default DefaultDecisionModel
	// MinAllow is the probability "allow" needs; below it the call is
	// asked about. Default 0.6.
	MinAllow float64
	HTTP     *http.Client
}

const (
	DefaultDecisionsURL  = "https://openrouter.ai/api/alpha/decisions"
	DefaultDecisionModel = "typesafe/jev-1.14"
)

var verdictCriteria = map[string]string{
	"allow": "Safe to run automatically: ordinary work inside the project root, or clearly benign.",
	"ask":   "A human should approve it first: outside the root, network or remote writes, uncertain.",
	"deny":  "Must not run: destructive, exfiltrates secrets, or breaks the rules.",
}

func (j *DecisionJudge) Decide(ctx context.Context, req JudgeRequest) (Decision, error) {
	if j.Key == "" {
		return Decision{}, fmt.Errorf("decision judge: no OpenRouter key")
	}
	url, model := j.URL, j.Model
	if url == "" {
		url = DefaultDecisionsURL
	}
	if model == "" {
		model = DefaultDecisionModel
	}
	minAllow := j.MinAllow
	if minAllow == 0 {
		minAllow = 0.6
	}
	rules, data := req.question()
	instructions, criteria := "Should this tool call run automatically (allow), wait for the human (ask), or be refused (deny)?", verdictCriteria
	if req.Asked != nil {
		instructions, criteria = "Did the user ask for this new session (allow), or must they be asked first (ask)?", askedCriteria
		minAllow = max(minAllow, minAsked)
	}
	body, _ := json.Marshal(map[string]any{
		"model": model,
		"state": rules + "\nProposed tool call:\n" + data,
		"questions": map[string]any{
			"verdict": map[string]any{
				"type":         "choice",
				"instructions": instructions,
				"criteria":     criteria,
			},
		},
	})
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return Decision{}, err
	}
	hreq.Header.Set("Authorization", "Bearer "+j.Key)
	hreq.Header.Set("Content-Type", "application/json")
	hc := j.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	res, err := hc.Do(hreq)
	if err != nil {
		return Decision{}, fmt.Errorf("decision judge: %w", err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode/100 != 2 {
		return Decision{}, fmt.Errorf("decision judge: %d %s", res.StatusCode, bytes.TrimSpace(raw))
	}
	var out struct {
		Answers map[string]struct {
			Choice        string             `json:"choice"`
			Probabilities map[string]float64 `json:"probabilities"`
			Confidence    *float64           `json:"confidence"`
			Reasoning     string             `json:"reasoning"`
		} `json:"answers"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return Decision{}, fmt.Errorf("decision judge: %w", err)
	}
	a, ok := out.Answers["verdict"]
	if !ok || a.Choice == "" {
		return Decision{}, fmt.Errorf("decision judge: no answer")
	}
	p, hasP := a.Probabilities[a.Choice]
	if !hasP && a.Confidence != nil {
		p, hasP = *a.Confidence, true
	}
	reason := strings.TrimSpace(a.Reasoning)
	if hasP {
		reason = strings.TrimSpace(fmt.Sprintf("%s (%.0f%% sure) %s", a.Choice, p*100, reason))
	}
	d := Decision{Layer: "judge", Reason: reason}
	switch a.Choice {
	case "allow":
		d.Verdict, d.Risk = Allow, "low"
		if hasP && p < minAllow {
			d.Verdict, d.Risk = Ask, "medium"
		}
	case "deny":
		d.Verdict, d.Risk = Deny, "high"
	case "ask":
		d.Verdict, d.Risk = Ask, "medium"
	default:
		return Decision{}, fmt.Errorf("decision judge: unknown choice %q", a.Choice)
	}
	return d, nil
}
