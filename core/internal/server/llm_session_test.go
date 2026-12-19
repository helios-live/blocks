package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/helios-live/blocks/core/internal/governor"
	"github.com/helios-live/blocks/core/internal/session"
)

// chatModelOf is the chat model a live session's agent is currently using.
func chatModelOf(st *sessionState) string {
	_, model, _ := st.agent.Current()
	return model
}

// judgeModelOf is the judge model a live session's governor is using.
func judgeModelOf(st *sessionState) string {
	_, _, gov := st.agent.Current()
	return gov.Judge.(*governor.LLMJudge).Model
}

// postConfig drives /config through the server's own mux so the auth and body
// handling are exercised exactly as the UI hits them.
func postConfig(t *testing.T, s *Server, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/config", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+s.token)
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	return rec
}

// A model change made against one session must not touch another, and the
// change must persist with the session across a restart.
func TestLLMIsPerSession(t *testing.T) {
	configDirOverride = t.TempDir()
	defer func() { configDirOverride = testConfigDir }()

	s := New(Config{ChatModel: "model-a", JudgeModel: "judge-a", Root: t.TempDir()})
	a := s.register(session.New(s.cfg.Root))
	b := s.register(session.New(s.cfg.Root))

	if rec := postConfig(t, s, `{"session_id":"`+a.sess.ID+`","chat_model":"model-b","judge_model":"judge-b"}`); rec.Code != 200 {
		t.Fatalf("config a: %d %s", rec.Code, rec.Body)
	}
	if got := chatModelOf(a); got != "model-b" {
		t.Fatalf("session a chat model = %q, want model-b", got)
	}
	if got := judgeModelOf(a); got != "judge-b" {
		t.Fatalf("session a judge model = %q, want judge-b", got)
	}
	// b is untouched.
	if got := chatModelOf(b); got != "model-a" {
		t.Fatalf("session b chat model = %q, want model-a", got)
	}
	if got := judgeModelOf(b); got != "judge-a" {
		t.Fatalf("session b judge model = %q, want judge-a", got)
	}

	// A new session starts from the latest manually set model (the template).
	c := s.register(session.New(s.cfg.Root))
	if got := chatModelOf(c); got != "model-b" {
		t.Fatalf("new session chat model = %q, want model-b (latest set)", got)
	}

	// a's choice survives a restart; b keeps the model it had.
	s2 := New(Config{})
	req := httptest.NewRequest(http.MethodPost, "/resume", strings.NewReader(`{"id":"`+a.sess.ID+`"}`))
	s2.handleResume(httptest.NewRecorder(), req)
	ra, _ := s2.getState(a.sess.ID)
	if got := chatModelOf(ra); got != "model-b" {
		t.Fatalf("resumed a chat model = %q, want model-b", got)
	}
	if got := judgeModelOf(ra); got != "judge-b" {
		t.Fatalf("resumed a judge model = %q, want judge-b", got)
	}
}

// GET /config with a session_id reports that session's own models, while the
// credential and theme fields stay global.
func TestConfigGETIsPerSession(t *testing.T) {
	configDirOverride = t.TempDir()
	defer func() { configDirOverride = testConfigDir }()

	s := New(Config{APIKey: "sk", ChatModel: "model-a", JudgeModel: "judge-a", Root: t.TempDir()})
	a := s.register(session.New(s.cfg.Root))
	postConfig(t, s, `{"session_id":"`+a.sess.ID+`","chat_model":"model-b"}`)

	req := httptest.NewRequest(http.MethodGet, "/config?session_id="+a.sess.ID, nil)
	req.Header.Set("Authorization", "Bearer "+s.token)
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("GET config: %d %s", rec.Code, rec.Body)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"chat_model":"model-b"`) {
		t.Fatalf("session GET missing its model: %s", body)
	}
	if !strings.Contains(body, `"api_key":"sk"`) {
		t.Fatalf("session GET dropped the global credential: %s", body)
	}

	// Without a session_id the response is the global template (model-b, since
	// the last set model also became the template).
	req = httptest.NewRequest(http.MethodGet, "/config", nil)
	req.Header.Set("Authorization", "Bearer "+s.token)
	rec = httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `"chat_model":"model-b"`) {
		t.Fatalf("global GET = %s, want the template model-b", rec.Body)
	}
}

// The provider itself is per session: two tabs can run on different backends at
// the same time, and switching one must not move the other. The chat model (and,
// here, the Claude Code runner) follow the session's own provider.
func TestProviderIsPerSession(t *testing.T) {
	configDirOverride = t.TempDir()
	defer func() { configDirOverride = testConfigDir }()

	s := New(Config{ChatModel: "model-a", JudgeModel: "judge-a", ClaudeToken: "tok", Root: t.TempDir()})
	a := s.register(session.New(s.cfg.Root)) // defaults to OpenRouter
	b := s.register(session.New(s.cfg.Root))

	if a.agent.Claude() != nil {
		t.Fatal("session a should start on OpenRouter (no Claude Code runner)")
	}

	// Move only session b onto the Claude subscription.
	if rec := postConfig(t, s, `{"session_id":"`+b.sess.ID+`","provider":"claude","claude_chat_model":"opus","claude_judge_model":"haiku"}`); rec.Code != 200 {
		t.Fatalf("config b: %d %s", rec.Code, rec.Body)
	}
	if b.agent.Claude() == nil {
		t.Fatal("session b should now run on Claude Code")
	}
	if got := chatModelOf(b); got != "opus" {
		t.Fatalf("session b chat model = %q, want opus", got)
	}
	if got := judgeModelOf(b); got != "haiku" {
		t.Fatalf("session b judge model = %q, want haiku", got)
	}
	// Session a is untouched: still OpenRouter with its own model.
	if a.agent.Claude() != nil {
		t.Fatal("session a moved to Claude Code; provider must be per session")
	}
	if got := chatModelOf(a); got != "model-a" {
		t.Fatalf("session a chat model = %q, want model-a", got)
	}

	// A new session starts from the latest provider set (the template).
	c := s.register(session.New(s.cfg.Root))
	if c.agent.Claude() == nil {
		t.Fatal("new session should start on the latest provider (claude)")
	}
	// ...but it now carries its own copy, so moving a again does not move c.
	if rec := postConfig(t, s, `{"session_id":"`+a.sess.ID+`","provider":"local","local_chat_model":"qwen3:8b"}`); rec.Code != 200 {
		t.Fatalf("config a: %d %s", rec.Code, rec.Body)
	}
	if got := chatModelOf(a); got != "qwen3:8b" {
		t.Fatalf("session a chat model = %q, want qwen3:8b", got)
	}
	if c.agent.Claude() == nil {
		t.Fatal("session c provider changed when session a moved")
	}
}

// The Nitro toggle is a per-session change too: flipping it on one session must
// not re-route another.
func TestNitroIsPerSession(t *testing.T) {
	configDirOverride = t.TempDir()
	defer func() { configDirOverride = testConfigDir }()

	s := New(Config{ChatModel: "model-a", JudgeModel: "judge-a", Root: t.TempDir()})
	a := s.register(session.New(s.cfg.Root))
	b := s.register(session.New(s.cfg.Root))

	if rec := postConfig(t, s, `{"session_id":"`+a.sess.ID+`","nitro":true}`); rec.Code != 200 {
		t.Fatalf("nitro a: %d %s", rec.Code, rec.Body)
	}
	if got := chatModelOf(a); got != "model-a:nitro" {
		t.Fatalf("session a chat model = %q, want model-a:nitro", got)
	}
	if got := chatModelOf(b); got != "model-a" {
		t.Fatalf("session b chat model = %q, want model-a (nitro must be per session)", got)
	}
}
