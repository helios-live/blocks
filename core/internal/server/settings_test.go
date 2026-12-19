package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/helios-live/blocks/core/internal/governor"
	"github.com/helios-live/blocks/core/internal/session"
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

func TestConfigRebindsTargetSessionOnly(t *testing.T) {
	configDirOverride = t.TempDir()
	defer func() { configDirOverride = testConfigDir }()

	s := New(Config{ChatModel: "model-a", JudgeModel: "judge-a", Root: t.TempDir()})
	a := s.register(session.New(s.cfg.Root))
	b := s.register(session.New(s.cfg.Root))

	// Changing settings against session a takes effect on a immediately.
	req := httptest.NewRequest(http.MethodPost, "/config",
		strings.NewReader(`{"session_id":"`+a.sess.ID+`","chat_model":"model-b","judge_model":"judge-b"}`))
	s.handleConfig(httptest.NewRecorder(), req)

	if _, model, gov := a.agent.Current(); model != "model-b" {
		t.Fatalf("live session chat model = %q, want model-b", model)
	} else if got := gov.Judge.(*governor.LLMJudge).Model; got != "judge-b" {
		t.Fatalf("live session judge model = %q, want judge-b", got)
	}
	// Session b keeps its own pinned wiring: models are per session.
	if _, model, gov := b.agent.Current(); model != "model-a" {
		t.Fatalf("session b chat model = %q, want model-a", model)
	} else if got := gov.Judge.(*governor.LLMJudge).Model; got != "judge-a" {
		t.Fatalf("session b judge model = %q, want judge-a", got)
	}

	// The chosen wiring also becomes the template a new session starts from.
	c := s.register(session.New(s.cfg.Root))
	if _, model, _ := c.agent.Current(); model != "model-b" {
		t.Fatalf("new session chat model = %q, want model-b (the latest set)", model)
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
	body := `{"session_id":"` + st.sess.ID + `","chat_model":"model-a","judge_model":"judge-a","nitro":true}`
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

// govMode is the permission mode the session's live agent is enforcing.
func govMode(st *sessionState) governor.Mode {
	_, _, gov := st.agent.Current()
	return gov.Mode
}

func TestModeIsPerSession(t *testing.T) {
	configDirOverride = t.TempDir()
	defer func() { configDirOverride = testConfigDir }()

	s := New(Config{APIKey: "sk", ChatModel: "model-a", JudgeModel: "judge-a"})
	a := s.register(session.New(t.TempDir()))
	b := s.register(session.New(t.TempDir()))
	if govMode(a) != governor.ModeDefault || govMode(b) != governor.ModeDefault {
		t.Fatalf("new sessions should start in default: %q %q", govMode(a), govMode(b))
	}

	req := httptest.NewRequest(http.MethodPost, "/mode", strings.NewReader(`{"session_id":"`+a.sess.ID+`","mode":"plan"}`))
	rec := httptest.NewRecorder()
	s.handleMode(rec, req)
	if rec.Code != 200 {
		t.Fatalf("set mode: code=%d body=%s", rec.Code, rec.Body)
	}
	if govMode(a) != governor.ModePlan {
		t.Fatalf("session a mode = %q, want plan", govMode(a))
	}
	if govMode(b) != governor.ModeDefault {
		t.Fatalf("session b changed to %q; modes must be per session", govMode(b))
	}

	// A config change rebinds every session but keeps each one's own mode.
	req = httptest.NewRequest(http.MethodPost, "/config", strings.NewReader(`{"chat_model":"model-b"}`))
	s.handleConfig(httptest.NewRecorder(), req)
	if govMode(a) != governor.ModePlan || govMode(b) != governor.ModeDefault {
		t.Fatalf("config change lost modes: a=%q b=%q", govMode(a), govMode(b))
	}

	// GET reports the session's mode.
	req = httptest.NewRequest(http.MethodGet, "/mode?session_id="+a.sess.ID, nil)
	rec = httptest.NewRecorder()
	s.handleMode(rec, req)
	if !strings.Contains(rec.Body.String(), `"plan"`) {
		t.Fatalf("GET /mode = %s", rec.Body)
	}

	// Unknown modes and sessions are rejected without changing anything.
	req = httptest.NewRequest(http.MethodPost, "/mode", strings.NewReader(`{"session_id":"`+a.sess.ID+`","mode":"bogus"}`))
	rec = httptest.NewRecorder()
	s.handleMode(rec, req)
	if rec.Code != http.StatusBadRequest || govMode(a) != governor.ModePlan {
		t.Fatalf("bogus mode: code=%d mode=%q", rec.Code, govMode(a))
	}
	req = httptest.NewRequest(http.MethodPost, "/mode", strings.NewReader(`{"session_id":"nope","mode":"plan"}`))
	rec = httptest.NewRecorder()
	s.handleMode(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown session: code=%d", rec.Code)
	}
}

func TestModePersistsIncludingBypass(t *testing.T) {
	configDirOverride = t.TempDir()
	defer func() { configDirOverride = testConfigDir }()

	plan := session.New(t.TempDir())
	plan.SetMode("plan")
	yolo := session.New(t.TempDir())
	yolo.SetMode("bypass")
	for _, x := range []*session.Session{plan, yolo} {
		if err := x.Save(sessionDir()); err != nil {
			t.Fatal(err)
		}
	}

	s := New(Config{})
	for id, want := range map[string]governor.Mode{plan.ID: governor.ModePlan, yolo.ID: governor.ModeBypass} {
		req := httptest.NewRequest(http.MethodPost, "/resume", strings.NewReader(`{"id":"`+id+`"}`))
		rec := httptest.NewRecorder()
		s.handleResume(rec, req)
		if rec.Code != 200 {
			t.Fatalf("resume: code=%d", rec.Code)
		}
		st, _ := s.getState(id)
		if govMode(st) != want {
			t.Fatalf("resumed mode = %q, want %q", govMode(st), want)
		}
		if !strings.Contains(rec.Body.String(), `"mode":"`+string(want)+`"`) {
			t.Fatalf("resume response missing mode %q: %s", want, rec.Body)
		}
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

	body := `{"session_id":"` + st.sess.ID + `","provider":"claude","claude_token":" tok-1 ","claude_chat_model":"opus"}`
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

	// The choice survives a restart: the global template and the token persist.
	s2 := New(Config{})
	if s2.cfg.Provider != providerClaude || s2.cfg.ClaudeToken != "tok-1" || s2.cfg.ClaudeChatModel != "opus" {
		t.Fatalf("claude settings not restored: %+v", s2.cfg)
	}

	// And the session's own choice survives a restart too.
	resumed := New(Config{})
	req = httptest.NewRequest(http.MethodPost, "/resume", strings.NewReader(`{"id":"`+st.sess.ID+`"}`))
	rec := httptest.NewRecorder()
	resumed.handleResume(rec, req)
	if rec.Code != 200 {
		t.Fatalf("resume: %d %s", rec.Code, rec.Body)
	}
	rst, _ := resumed.getState(st.sess.ID)
	if rst == nil || rst.agent.Claude() == nil {
		t.Fatalf("resumed session lost its claude choice")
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

// The local provider keeps its own endpoint, models and reasoning switch, and
// switching to it must not disturb the OpenRouter or Claude settings.
func TestConfigSwitchesToLocal(t *testing.T) {
	configDirOverride = t.TempDir()
	defer func() { configDirOverride = testConfigDir }()

	s := New(Config{Root: t.TempDir(), APIKey: "sk-or-keep", ChatModel: "openai/gpt-4o"})
	st := s.register(session.New(s.cfg.Root))

	// The default switch is applied without the user configuring anything.
	if s.cfg.LocalReason != defaultLocalReason || s.cfg.LocalBaseURL != defaultLocalBaseURL {
		t.Fatalf("local defaults = %q / %q", s.cfg.LocalReason, s.cfg.LocalBaseURL)
	}

	body := `{"session_id":"` + st.sess.ID + `","provider":"local","local_base_url":" http://127.0.0.1:11434/v1 ","local_chat_model":"qwen3:30b-a3b","local_judge_model":"qwen3:8b","local_reason":"/no_think"}`
	req := httptest.NewRequest(http.MethodPost, "/config", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+s.token)
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("config: %d %s", w.Code, w.Body)
	}

	// A local session runs on the plain provider client, not Claude Code.
	if st.agent.Claude() != nil {
		t.Fatal("local provider must not use Claude Code")
	}
	client, model, gov := st.agent.Current()
	if model != "qwen3:30b-a3b" {
		t.Fatalf("chat model = %q", model)
	}
	if client.Reason != "/no_think" {
		t.Fatalf("client reason = %q, want /no_think", client.Reason)
	}
	if !strings.Contains(client.BaseURL, "11434") {
		t.Fatalf("base url = %q", client.BaseURL)
	}
	if j := gov.Judge.(*governor.LLMJudge); j.Model != "qwen3:8b" {
		t.Fatalf("judge model = %q, want qwen3:8b", j.Model)
	}
	// The OpenRouter settings survive the switch.
	if s.cfg.APIKey != "sk-or-keep" || s.cfg.ChatModel != "openai/gpt-4o" {
		t.Fatalf("openrouter settings clobbered: %+v", s.cfg)
	}

	// The choice and its endpoint survive a restart.
	s2 := New(Config{})
	if s2.cfg.Provider != providerLocal || s2.cfg.LocalChatModel != "qwen3:30b-a3b" || s2.cfg.LocalJudgeModel != "qwen3:8b" {
		t.Fatalf("local settings not restored: %+v", s2.cfg)
	}
}

// Clearing the reasoning switch is a real choice (leave the model's own
// reasoning on) and must not be replaced by the default on the next launch.
func TestLocalReasonCanBeCleared(t *testing.T) {
	configDirOverride = t.TempDir()
	defer func() { configDirOverride = testConfigDir }()

	s := New(Config{Root: t.TempDir()})
	body := `{"provider":"local","local_reason":""}`
	req := httptest.NewRequest(http.MethodPost, "/config", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+s.token)
	s.mux.ServeHTTP(httptest.NewRecorder(), req)

	if s.cfg.LocalReason != "" {
		t.Fatalf("reason = %q, want empty", s.cfg.LocalReason)
	}
	if s2 := New(Config{}); s2.cfg.LocalReason != "" {
		t.Fatalf("cleared reason did not survive restart: %q", s2.cfg.LocalReason)
	}

	// Omitting the field entirely leaves the stored value alone.
	req = httptest.NewRequest(http.MethodPost, "/config", strings.NewReader(`{"theme":"dark"}`))
	req.Header.Set("Authorization", "Bearer "+s.token)
	s.mux.ServeHTTP(httptest.NewRecorder(), req)
	if s.cfg.LocalReason != "" {
		t.Fatalf("omitted reason changed the value: %q", s.cfg.LocalReason)
	}
}

// The local catalogue comes straight from the endpoint (not the cached
// OpenRouter list) and needs no API key.
func TestLocalModelsFromEndpoint(t *testing.T) {
	configDirOverride = t.TempDir()
	defer func() { configDirOverride = testConfigDir }()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			t.Errorf("upstream path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"object":"list","data":[{"id":"qwen3:30b-a3b","object":"model"}]}`)
	}))
	defer upstream.Close()

	s := New(Config{Root: t.TempDir(), Provider: providerLocal, LocalBaseURL: upstream.URL})

	req := httptest.NewRequest(http.MethodGet, "/models?provider=local", nil)
	req.Header.Set("Authorization", "Bearer "+s.token)
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("models: %d %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "qwen3:30b-a3b") {
		t.Fatalf("local models not served: %s", w.Body)
	}
}
