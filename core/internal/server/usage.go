package server

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/helios-live/blocks/core/internal/claudecode"
)

// UsageWindow is one plan limit: how much of it is used and when it resets.
type UsageWindow struct {
	Pct      float64 `json:"pct"`
	ResetsAt string  `json:"resets_at"`
}

// Usage is the Claude plan's limits, as Claude Code's /usage shows them.
type Usage struct {
	Plan     string       `json:"plan"`
	FiveHour *UsageWindow `json:"five_hour"`
	Weekly   *UsageWindow `json:"weekly"`
	At       time.Time    `json:"at"`
}

var usageCache struct {
	sync.Mutex
	u   *Usage
	err string
	// next is the earliest time to ask again.
	next time.Time
}

const (
	usageEvery      = time.Minute
	usageRetryLimit = 5 * time.Minute  // rate limited without a Retry-After
	usageRetryLogin = 15 * time.Minute // the login could not be renewed
)

// usageWait is a failure that says how long to hold off before asking again.
type usageWait struct {
	msg string
	d   time.Duration
}

func (e *usageWait) Error() string { return e.msg }

// handleUsage serves GET /usage: the plan limits, fetched at most once a
// minute with Claude Code's own login, which is renewed when it has expired.
// The last good answer is kept when a fetch fails, and rate limits are waited
// out.
func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	usageCache.Lock()
	defer usageCache.Unlock()
	if time.Now().After(usageCache.next) {
		// Not the request's context: a closed window must not kill Claude Code
		// halfway through saving a renewed login.
		u, err := fetchUsage(context.Background())
		wait := usageEvery
		if err != nil {
			usageCache.err = err.Error()
			var uw *usageWait
			if errors.As(err, &uw) {
				wait = uw.d
			}
			log.Printf("usage: %v (next try in %s)", err, wait)
		} else {
			usageCache.u, usageCache.err = u, ""
		}
		usageCache.next = time.Now().Add(wait)
	}
	if usageCache.u == nil {
		http.Error(w, "usage unavailable: "+usageCache.err, http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, usageCache.u)
}

type claudeCreds struct {
	OAuth struct {
		AccessToken      string `json:"accessToken"`
		SubscriptionType string `json:"subscriptionType"`
		ExpiresAt        int64  `json:"expiresAt"` // Unix milliseconds
	} `json:"claudeAiOauth"`
}

func (c claudeCreds) expired() bool {
	return c.OAuth.ExpiresAt > 0 && time.Now().UnixMilli() >= c.OAuth.ExpiresAt
}

// freshClaudeCreds reads the login, having Claude Code renew it if it expired.
// Chats may run on their own token, so nothing else is sure to renew it.
func freshClaudeCreds(ctx context.Context) (claudeCreds, error) {
	c, err := readClaudeCreds(ctx)
	if err != nil || !c.expired() {
		return c, err
	}
	rctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := claudecode.RenewLogin(rctx); err != nil {
		return c, &usageWait{err.Error(), usageRetryLogin}
	}
	if c, err = readClaudeCreds(ctx); err != nil {
		return c, err
	}
	if c.expired() {
		return c, &usageWait{"Claude login still expired after renewal", usageRetryLogin}
	}
	return c, nil
}

// retryAfter reads a Retry-After header: seconds or an HTTP date.
func retryAfter(h string) time.Duration {
	d := usageRetryLimit
	if n, err := strconv.Atoi(strings.TrimSpace(h)); err == nil {
		d = time.Duration(n) * time.Second
	} else if t, err := http.ParseTime(h); err == nil {
		d = time.Until(t)
	}
	return max(d, usageEvery)
}

// readClaudeCreds reads Claude Code's login: the macOS keychain, else
// ~/.claude/.credentials.json.
func readClaudeCreds(ctx context.Context) (claudeCreds, error) {
	var c claudeCreds
	var raw []byte
	if runtime.GOOS == "darwin" {
		raw, _ = exec.CommandContext(ctx, "security", "find-generic-password", "-s", "Claude Code-credentials", "-w").Output()
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		home, _ := os.UserHomeDir()
		b, err := os.ReadFile(filepath.Join(home, ".claude", ".credentials.json"))
		if err != nil {
			return c, err
		}
		raw = b
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return c, err
	}
	if c.OAuth.AccessToken == "" {
		return c, errString("no Claude login")
	}
	return c, nil
}

type errString string

func (e errString) Error() string { return string(e) }

func fetchUsage(ctx context.Context) (*Usage, error) {
	c, err := freshClaudeCreds(ctx)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", "https://api.anthropic.com/api/oauth/usage", nil)
	req.Header.Set("Authorization", "Bearer "+c.OAuth.AccessToken)
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, &usageWait{"HTTP " + resp.Status, retryAfter(resp.Header.Get("Retry-After"))}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, errString("HTTP " + resp.Status)
	}
	type win struct {
		Util     *float64 `json:"utilization"`
		Precise  *float64 `json:"utilization_precise"`
		ResetsAt string   `json:"resets_at"`
	}
	var body struct {
		FiveHour *win `json:"five_hour"`
		SevenDay *win `json:"seven_day"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, err
	}
	conv := func(x *win) *UsageWindow {
		if x == nil || (x.Util == nil && x.Precise == nil) {
			return nil
		}
		p := x.Util
		if x.Precise != nil {
			p = x.Precise
		}
		return &UsageWindow{Pct: *p, ResetsAt: x.ResetsAt}
	}
	return &Usage{Plan: c.OAuth.SubscriptionType, FiveHour: conv(body.FiveHour), Weekly: conv(body.SevenDay), At: time.Now()}, nil
}
