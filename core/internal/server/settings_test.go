package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alex/blocks/core/internal/governor"
	"github.com/alex/blocks/core/internal/session"
)

func TestSettingsRoundTrip(t *testing.T) {
	configDirOverride = t.TempDir()
	defer func() { configDirOverride = testConfigDir }()

	saveSettings(settings{APIKey: "sk-or-test", ChatModel: "m1", JudgeModel: "m2", Strict: true})
	got := loadSettings()
	if got.APIKey != "sk-or-test" || got.ChatModel != "m1" || got.JudgeModel != "m2" || !got.Strict {
		t.Fatalf("roundtrip mismatch: %+v", got)
	}

	p, _ := settingsPath()
	if info, err := os.Stat(p); err != nil {
		t.Fatalf("stat: %v", err)
	} else if info.Mode().Perm() != 0o600 {
		t.Fatalf("settings perm = %o, want 600", info.Mode().Perm())
	}
}

func TestSettingsLoadMissing(t *testing.T) {
	configDirOverride = t.TempDir()
	defer func() { configDirOverride = testConfigDir }()
	if got := loadSettings(); got.APIKey != "" {
		t.Fatalf("expected empty settings, got %+v", got)
	}
}

func TestServerRestoresSavedSettings(t *testing.T) {
	configDirOverride = t.TempDir()
	defer func() { configDirOverride = testConfigDir }()

	saveSettings(settings{APIKey: "sk-saved", ChatModel: "saved-chat", JudgeModel: "saved-judge"})
	s := New(Config{})
	if s.cfg.APIKey != "sk-saved" || s.cfg.ChatModel != "saved-chat" || s.cfg.JudgeModel != "saved-judge" {
		t.Fatalf("server did not restore saved settings: %+v", s.cfg)
	}

	// Explicit config must win over saved settings.
	s2 := New(Config{APIKey: "sk-explicit", ChatModel: "explicit"})
	if s2.cfg.APIKey != "sk-explicit" || s2.cfg.ChatModel != "explicit" || s2.cfg.JudgeModel != "saved-judge" {
		t.Fatalf("explicit config should win: %+v", s2.cfg)
	}
}

func TestServerModelDefaultsOnlyWithoutSaved(t *testing.T) {
	configDirOverride = t.TempDir()
	defer func() { configDirOverride = testConfigDir }()

	// With nothing saved, the built-in defaults apply.
	if s := New(Config{}); s.cfg.ChatModel != defaultChatModel || s.cfg.JudgeModel != defaultJudgeModel {
		t.Fatalf("defaults not applied: %+v", s.cfg)
	}

	// A persisted custom model must survive a restart even though the daemon
	// always passes an empty Config (the bug: a hardcoded env default shadowed
	// the saved value on every launch).
	saveSettings(settings{ChatModel: "deepseek/deepseek-v4.1-flash", JudgeModel: "openai/gpt-oss-20b"})
	s := New(Config{})
	if s.cfg.ChatModel != "deepseek/deepseek-v4.1-flash" || s.cfg.JudgeModel != "openai/gpt-oss-20b" {
		t.Fatalf("saved models did not survive restart: %+v", s.cfg)
	}
}

func TestApplyConfigRebindsLiveSession(t *testing.T) {
	configDirOverride = t.TempDir()
	defer func() { configDirOverride = testConfigDir }()

	s := New(Config{ChatModel: "model-a", JudgeModel: "judge-a", Root: t.TempDir()})
	st := s.register(session.New(s.cfg.Root))

	s.mu.Lock()
	s.cfg.ChatModel = "model-b"
	s.cfg.JudgeModel = "judge-b"
	s.mu.Unlock()
	s.applyConfig()

	if _, model, gov := st.agent.Current(); model != "model-b" {
		t.Fatalf("live session chat model = %q, want model-b", model)
	} else if got := gov.Judge.(*governor.LLMJudge).Model; got != "judge-b" {
		t.Fatalf("live session judge model = %q, want judge-b", got)
	}
}

func TestSettingsNitroRoundTrip(t *testing.T) {
	configDirOverride = t.TempDir()
	defer func() { configDirOverride = testConfigDir }()

	saveSettings(settings{ChatModel: "m1", Nitro: true})
	if got := loadSettings(); !got.Nitro {
		t.Fatalf("nitro flag did not round-trip: %+v", got)
	}
	if s := New(Config{}); !s.cfg.Nitro {
		t.Fatalf("server did not restore nitro flag: %+v", s.cfg)
	}
}

func TestChatModelNitroSuffix(t *testing.T) {
	tests := []struct {
		base  string
		nitro bool
		want  string
	}{
		{"anthropic/claude-sonnet-4.5", false, "anthropic/claude-sonnet-4.5"},
		{"anthropic/claude-sonnet-4.5", true, "anthropic/claude-sonnet-4.5:nitro"},
		// Switching modes must not stack suffixes.
		{"deepseek/deepseek-v4.1-flash:free", true, "deepseek/deepseek-v4.1-flash:nitro"},
		{"deepseek/deepseek-v4.1-flash:nitro", true, "deepseek/deepseek-v4.1-flash:nitro"},
		{"", true, ""},
	}
	for _, tt := range tests {
		if got := chatModel(tt.base, tt.nitro); got != tt.want {
			t.Fatalf("chatModel(%q, %v) = %q, want %q", tt.base, tt.nitro, got, tt.want)
		}
	}
}

func TestHandleConfigPartialUpdate(t *testing.T) {
	configDirOverride = t.TempDir()
	defer func() { configDirOverride = testConfigDir }()

	s := New(Config{APIKey: "sk-keep", ChatModel: "model-a", JudgeModel: "judge-a"})
	st := s.register(session.New(t.TempDir()))

	// A partial update (the Nitro toggle) must not clear the API key, and must
	// not deadlock: handleConfig releases s.mu before applyConfig re-locks it.
	body := `{"chat_model":"model-a","judge_model":"judge-a","nitro":true}`
	req := httptest.NewRequest(http.MethodPost, "/config", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.handleConfig(rec, req)
	if rec.Code != 200 {
		t.Fatalf("config status %d: %s", rec.Code, rec.Body.String())
	}
	if s.cfg.APIKey != "sk-keep" {
		t.Fatalf("partial update cleared API key: %q", s.cfg.APIKey)
	}
	if !s.cfg.Nitro {
		t.Fatalf("nitro flag not applied: %+v", s.cfg)
	}
	if _, model, _ := st.agent.Current(); model != "model-a:nitro" {
		t.Fatalf("live session chat model = %q, want model-a:nitro", model)
	}

	// An explicit empty key still clears it.
	req = httptest.NewRequest(http.MethodPost, "/config", strings.NewReader(`{"api_key":""}`))
	rec = httptest.NewRecorder()
	s.handleConfig(rec, req)
	if rec.Code != 200 || s.cfg.APIKey != "" {
		t.Fatalf("explicit clear failed: code=%d key=%q", rec.Code, s.cfg.APIKey)
	}
}

func TestSettingsModeRoundTrip(t *testing.T) {
	configDirOverride = t.TempDir()
	defer func() { configDirOverride = testConfigDir }()

	saveSettings(settings{ChatModel: "m1", Mode: "plan"})
	if got := loadSettings(); got.Mode != "plan" {
		t.Fatalf("mode did not round-trip: %+v", got)
	}
	if s := New(Config{}); s.cfg.Mode != "plan" {
		t.Fatalf("server did not restore mode: %+v", s.cfg)
	}
	// An unknown mode falls back to default.
	saveSettings(settings{ChatModel: "m1", Mode: "bogus"})
	if s := New(Config{}); s.cfg.Mode != "default" {
		t.Fatalf("invalid mode not normalized: %q", s.cfg.Mode)
	}
}

func TestHandleConfigSetsMode(t *testing.T) {
	configDirOverride = t.TempDir()
	defer func() { configDirOverride = testConfigDir }()

	s := New(Config{APIKey: "sk", ChatModel: "model-a", JudgeModel: "judge-a"})
	s.register(session.New(t.TempDir()))

	req := httptest.NewRequest(http.MethodPost, "/config", strings.NewReader(`{"mode":"acceptEdits"}`))
	rec := httptest.NewRecorder()
	s.handleConfig(rec, req)
	if rec.Code != 200 || s.cfg.Mode != "acceptEdits" {
		t.Fatalf("mode not set: code=%d mode=%q", rec.Code, s.cfg.Mode)
	}
	if s.cfg.APIKey != "sk" {
		t.Fatalf("mode update clobbered API key: %q", s.cfg.APIKey)
	}

	// An unknown mode is ignored, not persisted.
	req = httptest.NewRequest(http.MethodPost, "/config", strings.NewReader(`{"mode":"bogus"}`))
	rec = httptest.NewRecorder()
	s.handleConfig(rec, req)
	if s.cfg.Mode != "acceptEdits" {
		t.Fatalf("invalid mode changed config: %q", s.cfg.Mode)
	}
}

func TestTrackSessionPersists(t *testing.T) {
	configDirOverride = t.TempDir()
	defer func() { configDirOverride = testConfigDir }()

	s := New(Config{})
	s.trackSession("a", true)
	s.trackSession("b", true)
	s.trackSession("a", true) // duplicate ignored

	open := loadSettings().OpenSessions
	if len(open) != 2 || open[0] != "a" || open[1] != "b" {
		t.Fatalf("open sessions = %v, want [a b]", open)
	}

	s.trackSession("a", false)
	open = loadSettings().OpenSessions
	if len(open) != 1 || open[0] != "b" {
		t.Fatalf("after close = %v, want [b]", open)
	}

	if _, err := os.Stat(filepath.Join(configDirOverride, "settings.json")); err != nil {
		t.Fatalf("settings file not written: %v", err)
	}
}

func TestConfigSwitchesToClaude(t *testing.T) {
	configDirOverride = t.TempDir()
	defer func() { configDirOverride = testConfigDir }()

	s := New(Config{Root: t.TempDir()})
	st := s.register(session.New(s.cfg.Root))
	if st.agent.Claude() != nil {
		t.Fatal("new server should default to OpenRouter")
	}

	body := `{"provider":"claude","claude_token":" tok-1 ","claude_chat_model":"opus"}`
	req := httptest.NewRequest(http.MethodPost, "/config", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+s.token)
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("config: %d %s", w.Code, w.Body)
	}

	cc := st.agent.Claude()
	if cc == nil || cc.Token != "tok-1" {
		t.Fatalf("live session not on Claude Code: %+v", cc)
	}
	if _, model, gov := st.agent.Current(); model != "opus" {
		t.Fatalf("chat model = %q, want opus", model)
	} else if j := gov.Judge.(*governor.LLMJudge); j.Model != "haiku" {
		t.Fatalf("judge model = %q, want haiku", j.Model)
	}

	// The choice survives a restart.
	s2 := New(Config{})
	if s2.cfg.Provider != providerClaude || s2.cfg.ClaudeToken != "tok-1" || s2.cfg.ClaudeChatModel != "opus" {
		t.Fatalf("claude settings not restored: %+v", s2.cfg)
	}

	// Models follow the provider being picked.
	req = httptest.NewRequest(http.MethodGet, "/models?provider=claude", nil)
	req.Header.Set("Authorization", "Bearer "+s.token)
	w = httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if !strings.Contains(w.Body.String(), `"sonnet"`) {
		t.Fatalf("claude models not served: %s", w.Body)
	}
}
