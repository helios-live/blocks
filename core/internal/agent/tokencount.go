package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/helios-live/blocks/core/internal/provider"
)

// tokenCounter asks Anthropic's count_tokens endpoint for exact counts,
// with the Claude subscription token. Results are cached by content, so a
// refresh only pays for what is new.
type tokenCounter struct {
	mu    sync.Mutex
	cache map[string]int
}

var counter = &tokenCounter{cache: map[string]int{}}

const countURL = "https://api.anthropic.com/v1/messages/count_tokens"
const countModel = "claude-opus-5-5"

func countModelFor(model string) string {
	if strings.HasPrefix(model, "claude-") {
		return model
	}
	return countModel
}

// count returns the input_tokens of one count_tokens request, cached.
func (c *tokenCounter) count(ctx context.Context, token, model string, body map[string]any) (int, error) {
	body["model"] = model
	b, _ := json.Marshal(body)
	sum := sha256.Sum256(b)
	key := hex.EncodeToString(sum[:])
	c.mu.Lock()
	n, ok := c.cache[key]
	c.mu.Unlock()
	if ok {
		return n, nil
	}
	req, err := http.NewRequestWithContext(ctx, "POST", countURL, bytes.NewReader(b))
	if err != nil {
		return 0, err
	}
	req.Header.Set("authorization", "Bearer "+token)
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	req.Header.Set("content-type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	var out struct {
		InputTokens int `json:"input_tokens"`
	}
	if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&out) != nil {
		return 0, fmt.Errorf("count_tokens: HTTP %d", resp.StatusCode)
	}
	c.mu.Lock()
	c.cache[key] = out.InputTokens
	c.mu.Unlock()
	return out.InputTokens, nil
}

func userMsg(text string) []map[string]any {
	return []map[string]any{{"role": "user", "content": text}}
}

// exactCounts replaces the estimates in rep with exact counts where the API
// answers in time; items it could not count keep their estimate.
func exactCounts(token, model string, sys, tl, msgs, mem *ContextSection) {
	if token == "" {
		return
	}
	model = countModelFor(model)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	// The fixed cost of a one-message request: counted with "a" (one token).
	base, err := counter.count(ctx, token, model, map[string]any{"messages": userMsg("a")})
	if err != nil && model != countModel {
		model = countModel
		base, err = counter.count(ctx, token, model, map[string]any{"messages": userMsg("a")})
	}
	if err != nil {
		return
	}
	over := base - 1

	type job struct {
		it   *ContextItem
		body map[string]any
		sub  int
	}
	var jobs []job
	for _, sec := range []*ContextSection{sys, msgs, mem} {
		for i := range sec.Items {
			it := &sec.Items[i]
			if strings.TrimSpace(it.Content) == "" || it.images > 0 {
				continue
			}
			jobs = append(jobs, job{it, map[string]any{"messages": userMsg(it.Content)}, over})
		}
	}
	// Tools: each counted alone; the preamble the API adds once for any
	// tools is taken out of each and shown on the section total.
	var schemas []provider.ToolSchema
	for i := range tl.Items {
		var s provider.ToolSchema
		if json.Unmarshal([]byte(tl.Items[i].Content), &s) == nil {
			schemas = append(schemas, s)
		}
	}
	toolDefs := func(ss []provider.ToolSchema) []map[string]any {
		out := make([]map[string]any, 0, len(ss))
		for _, s := range ss {
			out = append(out, map[string]any{"name": s.Function.Name, "description": s.Function.Description, "input_schema": s.Function.Parameters})
		}
		return out
	}
	solo := make([]int, len(schemas))
	allTools := 0
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	var mu sync.Mutex
	run := func(f func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			f()
		}()
	}
	for _, j := range jobs {
		run(func() {
			if n, err := counter.count(ctx, token, model, j.body); err == nil {
				mu.Lock()
				j.it.Tokens, j.it.Exact = max(0, n-j.sub), true
				mu.Unlock()
			}
		})
	}
	if len(schemas) == len(tl.Items) && len(schemas) > 0 {
		for i := range schemas {
			run(func() {
				n, err := counter.count(ctx, token, model, map[string]any{"messages": userMsg("a"), "tools": toolDefs(schemas[i : i+1])})
				mu.Lock()
				if err == nil {
					solo[i] = n - base
				} else {
					solo[i] = -1
				}
				mu.Unlock()
			})
		}
		run(func() {
			if n, err := counter.count(ctx, token, model, map[string]any{"messages": userMsg("a"), "tools": toolDefs(schemas)}); err == nil {
				mu.Lock()
				allTools = n - base
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if allTools > 0 {
		ok, sum := true, 0
		for _, n := range solo {
			ok = ok && n >= 0
			sum += n
		}
		if ok {
			pre := 0
			if len(solo) > 1 {
				pre = (sum - allTools) / (len(solo) - 1)
			} else {
				pre = 0
			}
			for i := range tl.Items {
				tl.Items[i].Tokens, tl.Items[i].Exact = max(0, solo[i]-pre), true
			}
			tl.extra = allTools - (sum - pre*len(solo))
		}
	}
}
