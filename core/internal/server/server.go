// Package server exposes the agent core over local HTTP + SSE.
package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/helios-live/blocks/core/internal/agent"
	"github.com/helios-live/blocks/core/internal/claudecode"
	"github.com/helios-live/blocks/core/internal/governor"
	"github.com/helios-live/blocks/core/internal/orchestrator"
	"github.com/helios-live/blocks/core/internal/provider"
	"github.com/helios-live/blocks/core/internal/session"
	"github.com/helios-live/blocks/core/internal/tools"
	"github.com/helios-live/blocks/core/internal/web"
)

type Config struct {
	APIKey     string
	BaseURL    string
	ChatModel  string
	JudgeModel string
	Theme      string
	Root       string
	Strict     bool
	Nitro      bool

	// Provider picks the model backend: providerOpenRouter, providerLocal
	// (any OpenAI-compatible endpoint, e.g. Ollama on this machine) or
	// providerClaude (Claude Code on the user's subscription). Claude has its
	// own models and a long-lived token from `claude setup-token`; the local
	// provider has its own base URL, models and optional reasoning switch.
	Provider         string
	ClaudeToken      string
	ClaudeChatModel  string
	ClaudeJudgeModel string
	LocalBaseURL     string
	LocalChatModel   string
	LocalJudgeModel  string
	// LocalReason is the switch stamped into the local model's system message
	// (default "/no_think"). LocalReasonSet distinguishes "not configured",
	// which keeps the default, from "explicitly cleared" (reasoning left on).
	LocalReason    string
	LocalReasonSet bool
}

const (
	providerOpenRouter = "openrouter"
	providerClaude     = "claude"
	providerLocal      = "local"
	// providerLoc is Claude Code (same token and models as providerClaude)
	// in loc's tool mode: one persistent JS tool, loc's small prompt, and
	// finish() to end a task in one model turn. Its judge is a decision
	// model (OpenRouter Decisions API) when an OpenRouter key is set.
	providerLoc = "loc"
)

// Defaults for the local provider, matching the local-ai setup in
// ~/Projects/local-ai (Ollama serving Qwen3-30B-A3B on 127.0.0.1:11434).
const (
	defaultLocalBaseURL = "http://127.0.0.1:11434/v1"
	defaultLocalModel   = "qwen3:30b-a3b"
	// defaultLocalReason is Qwen3's own switch for suppressing the thinking
	// block. Tool loops are unusable without it: a single trivial prompt costs
	// over a thousand reasoning tokens, and Ollama's think:false flag only
	// stops it parsing the block out (the tokens stay in the visible content).
	defaultLocalReason = "/no_think"
	// localAPIKey is a placeholder: OpenAI-compatible servers usually ignore
	// the key, but the client always sends the Authorization header.
	localAPIKey = "local"
)

// validProvider reports whether a provider id is one we know about.
func validProvider(p string) bool {
	return p == providerOpenRouter || p == providerClaude || p == providerLocal || p == providerLoc
}

// OpenRouter routing variants. Nitro sorts providers by throughput; the base
// (normal) id lets OpenRouter pick by its default price/quality balance.
const (
	nitroSuffix = ":nitro"
)

// routingVariants are the OpenRouter variant suffixes we strip before applying
// our own, so switching modes never produces a double suffix like ":free:nitro".
var routingVariants = []string{":nitro", ":floor", ":free", ":extended", ":online"}

// chatModel applies the Nitro routing variant to a base model id.
func chatModel(base string, nitro bool) string {
	if !nitro || base == "" {
		return base
	}
	for _, v := range routingVariants {
		base = strings.TrimSuffix(base, v)
	}
	return base + nitroSuffix
}

// Defaults used only when neither the environment nor the saved settings
// supplied a model, so a persisted choice always wins across restarts.
const (
	defaultChatModel  = "anthropic/claude-sonnet-4.5"
	defaultJudgeModel = "openai/gpt-4o-mini"
)

// sessionState is one conversation/tab, independent of the others.
type sessionState struct {
	mu      sync.Mutex
	sess    *session.Session
	agent   *agent.Agent
	permit  *broker
	cancel  context.CancelFunc
	running bool
	closed  bool // its tab is gone: nothing may start a turn
	// pending holds the approval request the agent is currently blocked on, if
	// any. It lets the UI recover a permission card that was missed while the
	// event stream was disconnected.
	pending *agent.Event
	// queue holds user messages sent while the agent was busy. They are picked
	// up one after another as soon as the current turn finishes, so the user can
	// keep typing without cancelling and restarting the agent.
	queue []session.Prompt
	// subs tracks the subagents this session has delegated to. The command
	// bridge UI groups them into current / paused / done.
	subs *orchestrator.Manager
	// runner executes this session's subagents; applyConfig rebinds it.
	runner *subagentRunner
	// subTool is the orchestrator's subagent tool. The HTTP spawn path goes
	// through it too, so both entry points actually run the work.
	subTool *tools.SubagentTool
	// openTool lets the session's agent open other sessions.
	openTool *tools.OpenSessionTool
	// ljobs are the js tool's background jobs this session started, oldest
	// first (the jobs button and the job chips in the UI).
	ljobs []tools.LocJob
}

type Server struct {
	cfg   Config
	mux   *http.ServeMux
	token string

	mu       sync.Mutex
	sessions map[string]*sessionState
	lastID   string
	store    settings
	projects *projectStore

	// Model catalogue cache: the provider's list changes slowly, so one fetch
	// serves every Settings open for modelCacheTTL.
	modelsMu sync.Mutex
	models   []provider.Model
	modelsAt time.Time

	mcp  *mcpHost
	addr string
}

const modelCacheTTL = 10 * time.Minute

// newToken returns a random hex id (auth token, project id).
func newToken() string {
	var b [24]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func New(cfg Config) *Server {
	s := &Server{
		cfg:      cfg,
		mux:      http.NewServeMux(),
		sessions: map[string]*sessionState{},
		projects: loadProjects(),
	}
	s.mcp = newMCPHost(s)
	s.store = loadSettings()
	// Environment/flag config wins; otherwise restore what the user saved last run.
	if cfg.APIKey == "" {
		s.cfg.APIKey = s.store.APIKey
	}
	if cfg.ChatModel == "" {
		s.cfg.ChatModel = s.store.ChatModel
	}
	if cfg.JudgeModel == "" {
		s.cfg.JudgeModel = s.store.JudgeModel
	}
	if cfg.Theme == "" {
		s.cfg.Theme = s.store.Theme
	}
	if !cfg.Strict {
		s.cfg.Strict = s.store.Strict
	}
	if !cfg.Nitro {
		s.cfg.Nitro = s.store.Nitro
	}
	if cfg.Provider == "" {
		s.cfg.Provider = s.store.Provider
	}
	if !validProvider(s.cfg.Provider) {
		s.cfg.Provider = providerOpenRouter
	}
	if cfg.ClaudeToken == "" {
		s.cfg.ClaudeToken = s.store.ClaudeToken
	}
	s.cfg.ClaudeChatModel = s.store.ClaudeChatModel
	if s.cfg.ClaudeChatModel == "" {
		s.cfg.ClaudeChatModel = claudecode.DefaultChatModel
	}
	s.cfg.ClaudeJudgeModel = s.store.ClaudeJudgeModel
	if s.cfg.ClaudeJudgeModel == "" {
		s.cfg.ClaudeJudgeModel = claudecode.DefaultJudgeModel
	}
	// The local provider keeps its own endpoint and models so switching back
	// and forth never loses the remote setup.
	s.cfg.LocalBaseURL = cfg.LocalBaseURL
	if s.cfg.LocalBaseURL == "" {
		s.cfg.LocalBaseURL = s.store.LocalBaseURL
	}
	if s.cfg.LocalBaseURL == "" {
		s.cfg.LocalBaseURL = defaultLocalBaseURL
	}
	s.cfg.LocalChatModel = s.store.LocalChatModel
	if s.cfg.LocalChatModel == "" {
		s.cfg.LocalChatModel = defaultLocalModel
	}
	s.cfg.LocalJudgeModel = s.store.LocalJudgeModel
	if s.cfg.LocalJudgeModel == "" {
		s.cfg.LocalJudgeModel = s.cfg.LocalChatModel
	}
	// The reasoning switch is deliberately not defaulted from the environment:
	// an empty value is a valid choice (leave the model's reasoning on), so
	// only an explicit setting can clear it.
	s.cfg.LocalReason, s.cfg.LocalReasonSet = defaultLocalReason, true
	if cfg.LocalReasonSet {
		s.cfg.LocalReason, s.cfg.LocalReasonSet = cfg.LocalReason, true
	}
	if s.store.LocalReason != nil {
		s.cfg.LocalReason, s.cfg.LocalReasonSet = *s.store.LocalReason, true
	}
	s.cfg.BaseURL = cfg.BaseURL
	if s.cfg.ChatModel == "" {
		s.cfg.ChatModel = defaultChatModel
	}
	if s.cfg.JudgeModel == "" {
		s.cfg.JudgeModel = defaultJudgeModel
	}
	s.token = newToken()
	// Backfill projects for any roots from sessions created before projects existed.
	roots := []string{}
	for _, m := range session.List(sessionDir()) {
		roots = append(roots, m.Root)
	}
	s.projects.seedFromSessions(roots)
	// Sessions untouched for over a week drop out of the default lists but
	// remain recoverable from the archive.
	session.ArchiveStale(sessionDir(), 7*24*time.Hour)
	s.routes()
	return s
}

func (s *Server) Token() string { return s.token }

func (s *Server) routes() {
	s.mux.Handle("/", http.FileServer(http.FS(web.FS)))
	s.mux.HandleFunc("/session", s.auth(s.handleSession))
	s.mux.HandleFunc("/sessions", s.auth(s.handleSessions))
	s.mux.HandleFunc("/resume", s.auth(s.handleResume))
	s.mux.HandleFunc("/rename", s.auth(s.handleRename))
	s.mux.HandleFunc("/archive", s.auth(s.handleArchive))
	s.mux.HandleFunc("/delete", s.auth(s.handleDelete))
	s.mux.HandleFunc("/projects", s.auth(s.handleProjects))
	s.mux.HandleFunc("/search", s.auth(s.handleSearch))
	s.mux.HandleFunc("/project", s.auth(s.handleProject))
	s.mux.HandleFunc("/close", s.auth(s.handleClose))
	s.mux.HandleFunc("/message", s.auth(s.handleMessage))
	s.mux.HandleFunc("/status", s.auth(s.handleStatus))
	s.mux.HandleFunc("/context", s.auth(s.handleContext))
	s.mux.HandleFunc("/prune", s.auth(s.handlePrune))
	s.mux.HandleFunc("/usage", s.auth(s.handleUsage))
	s.mux.HandleFunc("/subagents", s.auth(s.handleSubagents))
	s.mux.HandleFunc("/queue", s.auth(s.handleQueue))
	s.mux.HandleFunc("/jobs/stop", s.auth(s.handleJobStop))
	s.mux.HandleFunc("/jobs/output", s.auth(s.handleJobOutput))
	s.mux.HandleFunc("/events", s.auth(s.handleEvents))
	s.mux.HandleFunc("/permission", s.auth(s.handlePermission))
	s.mux.HandleFunc("/answer", s.auth(s.handleAnswer))
	s.mux.HandleFunc("/cancel", s.auth(s.handleCancel))
	s.mux.HandleFunc("/config", s.auth(s.handleConfig))
	s.mux.HandleFunc("/mode", s.auth(s.handleMode))
	s.mux.HandleFunc("/models", s.auth(s.handleModels))
	s.mux.HandleFunc("/file", s.auth(s.handleFile))
	s.mux.HandleFunc("/health", s.handleHealth)
	s.mux.HandleFunc("/mcp/", s.auth(s.mcp.handle))
}

// Listen starts the server on 127.0.0.1:0 and returns the actual address.
func (s *Server) Listen() (net.Addr, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s.setAddr(ln.Addr())
	go http.Serve(ln, s.mux)
	return ln.Addr(), nil
}

func (s *Server) Serve(ln net.Listener) error {
	s.setAddr(ln.Addr())
	return http.Serve(ln, s.mux)
}

func (s *Server) setAddr(a net.Addr) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.addr = a.String()
}

// baseURL is where Claude Code reaches this server's MCP route.
func (s *Server) baseURL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return "http://" + s.addr
}

// llmFromConfig snapshots the current global config as a session LLM value.
// This is the template every new session captures, so a new tab starts on the
// latest manually set model. Callers hold s.mu.
func (s *Server) llmFromConfig() session.LLM {
	llm := session.LLM{
		Provider:         s.cfg.Provider,
		ChatModel:        s.cfg.ChatModel,
		JudgeModel:       s.cfg.JudgeModel,
		Nitro:            s.cfg.Nitro,
		ClaudeChatModel:  s.cfg.ClaudeChatModel,
		ClaudeJudgeModel: s.cfg.ClaudeJudgeModel,
		LocalBaseURL:     s.cfg.LocalBaseURL,
		LocalChatModel:   s.cfg.LocalChatModel,
		LocalJudgeModel:  s.cfg.LocalJudgeModel,
	}
	if s.cfg.LocalReasonSet {
		r := s.cfg.LocalReason
		llm.LocalReason = &r
	}
	return llm
}

// llmFor is the model wiring in effect for a session: its own pinned choice if
// it has one, otherwise the current global config (a session created before
// LLM choices were per-session). Callers hold s.mu.
func (s *Server) llmFor(sess *session.Session) session.LLM {
	if llm := sess.CurrentLLM(); llm != nil {
		return *llm
	}
	return s.llmFromConfig()
}

// localReasonOf dereferences the optional local reasoning switch.
func localReasonOf(llm session.LLM) string {
	if llm.LocalReason == nil {
		return ""
	}
	return *llm.LocalReason
}

// backend is the model wiring for the current config: the provider client,
// the Claude Code runner (nil unless Claude is selected), the chat model, and
// the judge. The governor carries the session's own permission mode. Callers
// hold s.mu.
func (s *Server) backend(sess *session.Session) (*provider.Client, *claudecode.Runner, string, *governor.Governor) {
	llm := s.llmFor(sess)
	if llm.Provider == providerLocal {
		// A local endpoint has no API key; the client sends the placeholder
		// because OpenAI-compatible servers expect the header to be present.
		client := provider.NewClient(llm.LocalBaseURL, localAPIKey)
		client.Reason = localReasonOf(llm)
		gov := &governor.Governor{
			Root:   sess.Root,
			Strict: s.cfg.Strict,
			Mode:   sessionMode(sess),
			Judge:  &governor.LLMJudge{Client: client, Model: llm.LocalJudgeModel},
		}
		return client, nil, llm.LocalChatModel, gov
	}
	client := provider.NewClient(s.cfg.BaseURL, s.cfg.APIKey)
	gov := &governor.Governor{
		Root:   sess.Root,
		Strict: s.cfg.Strict,
		Mode:   sessionMode(sess),
		Judge:  &governor.LLMJudge{Client: client, Model: llm.JudgeModel},
	}
	if llm.Provider != providerClaude && llm.Provider != providerLoc {
		return client, nil, chatModel(llm.ChatModel, llm.Nitro), gov
	}
	cc := &claudecode.Runner{Token: s.cfg.ClaudeToken, Loc: llm.Provider == providerLoc}
	gov.Judge = &governor.LLMJudge{Client: cc, Model: llm.ClaudeJudgeModel}
	if cc.Loc && s.cfg.APIKey != "" {
		gov.Judge = &governor.DecisionJudge{Key: s.cfg.APIKey}
	}
	return client, cc, llm.ClaudeChatModel, gov
}

// defaultModeLocked is the permission mode new sessions start in: the user's
// saved choice, else governor.ModeDefault. Callers hold s.mu.
func (s *Server) defaultModeLocked() governor.Mode {
	if governor.ValidMode(s.store.DefaultMode) {
		return governor.Mode(s.store.DefaultMode)
	}
	return governor.ModeDefault
}

// sessionMode is the session's permission mode, falling back to the default
// for sessions that never chose one (or carry an unknown value).
func sessionMode(sess *session.Session) governor.Mode {
	m := sess.CurrentMode()
	if !governor.ValidMode(m) {
		return governor.ModeDefault
	}
	return governor.Mode(m)
}

// rebind pushes the current config and the session's mode into one live
// session's agent and subagent runner. Callers hold s.mu.
func (s *Server) rebind(st *sessionState) {
	client, cc, model, gov := s.backend(st.sess)
	st.agent.Configure(client, model, gov)
	st.agent.SetClaude(cc)
	st.runner.setBackend(client, cc, model, gov)
}

// reloadInstructions re-reads the user's global instruction file and hands it
// to every live session. Called from applyConfig so editing the file takes
// effect on the next turn, without restarting the app.
func (s *Server) reloadInstructions() {
	instr := agent.LoadInstructions()
	for _, st := range s.sessions {
		st.agent.Instructions = instr
		st.runner.setInstructions(instr)
	}
}

// handleMode reads (GET ?session_id=) or sets (POST {session_id, mode}) one
// session's permission mode. The change applies from the next tool call and
// only to that session; other tabs keep their own modes.
func (s *Server) handleMode(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		st, _ := s.getState(r.URL.Query().Get("session_id"))
		if st == nil {
			http.Error(w, "session not found", http.StatusNotFound)
			return
		}
		writeJSON(w, map[string]any{"mode": string(sessionMode(st.sess))})
		return
	}
	var body struct {
		SessionID string `json:"session_id"`
		Mode      string `json:"mode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !governor.ValidMode(body.Mode) {
		http.Error(w, "unknown mode", http.StatusBadRequest)
		return
	}
	st, _ := s.getState(body.SessionID)
	if st == nil || (body.SessionID != "" && st.sess.ID != body.SessionID) {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}
	st.sess.SetMode(body.Mode)
	s.mu.Lock()
	s.rebind(st)
	s.mu.Unlock()
	if err := st.sess.Save(sessionDir()); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "mode": body.Mode})
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("Authorization")
		want := "Bearer " + s.token
		if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"ok": true})
}

// getState resolves a session by id, falling back to the most recent one.
func (s *Server) getState(id string) (*sessionState, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id == "" {
		id = s.lastID
	}
	st := s.sessions[id]
	if st == nil {
		return nil, id
	}
	return st, id
}

// handleConfig lets the UI set the API key and models after launch. The key
// stays in this process's memory only; it is never written to disk or logged.
func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		sessionID := r.URL.Query().Get("session_id")
		s.mu.Lock()
		// The model fields describe the session being asked about (its own
		// pinned choice, else the global template); credentials and theme are
		// always process-wide.
		llm := s.llmFromConfig()
		if sessionID != "" {
			if st := s.sessions[sessionID]; st != nil {
				llm = s.llmFor(st.sess)
			}
		}
		resp := map[string]any{
			"api_key":            s.cfg.APIKey,
			"theme":              s.cfg.Theme,
			"strict":             s.cfg.Strict,
			"default_mode":       string(s.defaultModeLocked()),
			"claude_token":       s.cfg.ClaudeToken,
			"provider":           llm.Provider,
			"chat_model":         llm.ChatModel,
			"judge_model":        llm.JudgeModel,
			"nitro":              llm.Nitro,
			"claude_chat_model":  llm.ClaudeChatModel,
			"claude_judge_model": llm.ClaudeJudgeModel,
			"local_base_url":     llm.LocalBaseURL,
			"local_chat_model":   llm.LocalChatModel,
			"local_judge_model":  llm.LocalJudgeModel,
			"local_reason":       localReasonOf(llm),
		}
		// Where the global instructions came from, so Settings can show which
		// file is in force. Empty when neither candidate exists.
		if instr := agent.LoadInstructions(); instr != nil {
			resp["instructions_path"] = instr.Path
		}
		s.mu.Unlock()
		writeJSON(w, resp)
		return
	}
	var body struct {
		SessionID string `json:"session_id"`

		APIKey     *string `json:"api_key"`
		ChatModel  *string `json:"chat_model"`
		JudgeModel *string `json:"judge_model"`
		Theme      string  `json:"theme"`
		Strict     *bool   `json:"strict"`
		Nitro      *bool   `json:"nitro"`
		// DefaultMode is the permission mode new sessions start in.
		DefaultMode *string `json:"default_mode"`

		Provider         string  `json:"provider"`
		ClaudeToken      *string `json:"claude_token"`
		ClaudeChatModel  *string `json:"claude_chat_model"`
		ClaudeJudgeModel *string `json:"claude_judge_model"`

		LocalBaseURL    *string `json:"local_base_url"`
		LocalChatModel  *string `json:"local_chat_model"`
		LocalJudgeModel *string `json:"local_judge_model"`
		LocalReason     *string `json:"local_reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// hasLLM reports whether the request carries any model/provider intent, so
	// a theme-only update never disturbs a session's or the global models.
	hasLLM := body.Provider != "" || body.ChatModel != nil || body.JudgeModel != nil ||
		body.Nitro != nil || body.ClaudeChatModel != nil || body.ClaudeJudgeModel != nil ||
		body.LocalBaseURL != nil || body.LocalChatModel != nil || body.LocalJudgeModel != nil ||
		body.LocalReason != nil

	s.mu.Lock()
	// Credentials, theme and the strict flag are process-wide, not per session:
	// they describe this installation rather than one conversation.
	// APIKey may be cleared by sending an explicit empty string; omitting it
	// leaves the stored key untouched (e.g. the Nitro toggle).
	if body.APIKey != nil {
		s.cfg.APIKey = *body.APIKey
		s.store.APIKey = *body.APIKey
	}
	if body.Theme != "" {
		s.cfg.Theme = body.Theme
		s.store.Theme = body.Theme
	}
	if body.Strict != nil {
		s.cfg.Strict = *body.Strict
		s.store.Strict = *body.Strict
	}
	if body.DefaultMode != nil {
		if !governor.ValidMode(*body.DefaultMode) {
			s.mu.Unlock()
			http.Error(w, "unknown mode", http.StatusBadRequest)
			return
		}
		s.store.DefaultMode = *body.DefaultMode
	}
	if body.ClaudeToken != nil {
		s.cfg.ClaudeToken = strings.TrimSpace(*body.ClaudeToken)
		s.store.ClaudeToken = s.cfg.ClaudeToken
	}

	// changed is the session whose own LLM choice was updated, so it can be
	// persisted after the lock is released (Save takes the session's own lock).
	var changed *session.Session
	if hasLLM {
		// Merge the update onto the target's current choice, so a partial
		// update (e.g. the Nitro toggle) keeps everything else. Without a
		// session_id the target is the global template itself.
		target := (*session.Session)(nil)
		if body.SessionID != "" {
			if st := s.sessions[body.SessionID]; st != nil {
				target = st.sess
			}
		}
		llm := s.llmFromConfig()
		if target != nil {
			llm = s.llmFor(target)
		}
		if validProvider(body.Provider) {
			llm.Provider = body.Provider
		}
		// Models must be non-empty; an empty value keeps what is already set.
		if body.ChatModel != nil && *body.ChatModel != "" {
			llm.ChatModel = *body.ChatModel
		}
		if body.JudgeModel != nil && *body.JudgeModel != "" {
			llm.JudgeModel = *body.JudgeModel
		}
		if body.Nitro != nil {
			llm.Nitro = *body.Nitro
		}
		if body.ClaudeChatModel != nil && *body.ClaudeChatModel != "" {
			llm.ClaudeChatModel = *body.ClaudeChatModel
		}
		if body.ClaudeJudgeModel != nil && *body.ClaudeJudgeModel != "" {
			llm.ClaudeJudgeModel = *body.ClaudeJudgeModel
		}
		if body.LocalBaseURL != nil && *body.LocalBaseURL != "" {
			llm.LocalBaseURL = *body.LocalBaseURL
		}
		if body.LocalChatModel != nil && *body.LocalChatModel != "" {
			llm.LocalChatModel = *body.LocalChatModel
		}
		if body.LocalJudgeModel != nil && *body.LocalJudgeModel != "" {
			llm.LocalJudgeModel = *body.LocalJudgeModel
		}
		// LocalReason may be cleared on purpose (reasoning left on), so only an
		// omitted field preserves the current value.
		if body.LocalReason != nil {
			reason := strings.TrimSpace(*body.LocalReason)
			llm.LocalReason = &reason
		}
		if target != nil {
			target.SetLLM(&llm)
			changed = target
		}
		// The chosen wiring also becomes the global template so a new session
		// starts on the latest model the user set. Sessions already open keep
		// their own pinned copy.
		s.applyLLMToConfig(llm)
	}
	err := saveSettings(s.store)
	s.mu.Unlock()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// Persist the changed session's own copy so the choice survives a restart.
	if changed != nil {
		changed.Save(sessionDir())
	}
	// Rebind live sessions so a model change takes effect immediately, without
	// closing and reopening the tab. applyConfig takes s.mu itself, so the lock
	// above must already be released.
	s.applyConfig()
	writeJSON(w, map[string]any{"ok": true})
}

// applyLLMToConfig writes a merged LLM selection into the server's global
// config and the persisted settings (the template new sessions copy). Callers
// hold s.mu.
func (s *Server) applyLLMToConfig(llm session.LLM) {
	s.cfg.Provider = llm.Provider
	s.cfg.ChatModel = llm.ChatModel
	s.cfg.JudgeModel = llm.JudgeModel
	s.cfg.Nitro = llm.Nitro
	s.cfg.ClaudeChatModel = llm.ClaudeChatModel
	s.cfg.ClaudeJudgeModel = llm.ClaudeJudgeModel
	s.cfg.LocalBaseURL = llm.LocalBaseURL
	s.cfg.LocalChatModel = llm.LocalChatModel
	s.cfg.LocalJudgeModel = llm.LocalJudgeModel
	if llm.LocalReason != nil {
		s.cfg.LocalReason, s.cfg.LocalReasonSet = *llm.LocalReason, true
	}
	s.store.Provider = llm.Provider
	s.store.ChatModel = llm.ChatModel
	s.store.JudgeModel = llm.JudgeModel
	s.store.Nitro = llm.Nitro
	s.store.ClaudeChatModel = llm.ClaudeChatModel
	s.store.ClaudeJudgeModel = llm.ClaudeJudgeModel
	s.store.LocalBaseURL = llm.LocalBaseURL
	s.store.LocalChatModel = llm.LocalChatModel
	s.store.LocalJudgeModel = llm.LocalJudgeModel
	s.store.LocalReason = llm.LocalReason
}

// applyConfig pushes the current config into every live session's agent and
// judge. Callers must not hold s.mu.
func (s *Server) applyConfig() {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Picking up an edited instruction file costs one stat per candidate, so it
	// rides along with the model rebind the settings UI already triggers.
	s.reloadInstructions()
	for _, st := range s.sessions {
		s.rebind(st)
	}
}

// handleModels returns the provider's model catalogue for the Settings picker,
// cached briefly so opening Settings does not re-fetch on every click.
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	baseURL, apiKey := s.cfg.BaseURL, s.cfg.APIKey
	localURL := s.cfg.LocalBaseURL
	prov := s.cfg.Provider
	s.mu.Unlock()
	// Settings asks for the provider being picked, which may not be saved yet.
	if p := r.URL.Query().Get("provider"); p != "" {
		prov = p
	}
	if prov == providerClaude || prov == providerLoc {
		writeJSON(w, map[string]any{"models": claudecode.Models})
		return
	}
	// The local endpoint (Ollama) needs no key and lists only what is pulled,
	// so it must not share the OpenRouter catalogue cache.
	if prov == providerLocal {
		s.localModels(w, r, localURL)
		return
	}

	s.modelsMu.Lock()
	if s.models != nil && time.Since(s.modelsAt) < modelCacheTTL {
		models := s.models
		s.modelsMu.Unlock()
		writeJSON(w, map[string]any{"models": models})
		return
	}
	s.modelsMu.Unlock()

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	models, err := provider.NewClient(baseURL, apiKey).ListModels(ctx)
	if err != nil {
		// Serve a stale catalogue rather than nothing if we have one.
		s.modelsMu.Lock()
		stale := s.models
		s.modelsMu.Unlock()
		if stale != nil {
			writeJSON(w, map[string]any{"models": stale, "stale": true})
			return
		}
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	s.modelsMu.Lock()
	s.models = models
	s.modelsAt = time.Now()
	s.modelsMu.Unlock()
	writeJSON(w, map[string]any{"models": models})
}

// localModels serves the catalogue of a local OpenAI-compatible endpoint. It is
// not cached: a local server is fast to query and its list changes whenever the
// user pulls or removes a model, so a stale answer would be actively wrong.
func (s *Server) localModels(w http.ResponseWriter, r *http.Request, baseURL string) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	models, err := provider.NewClient(baseURL, localAPIKey).ListModels(ctx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	// Ollama reports the tag as the name; make the picker show something human.
	for i := range models {
		if models[i].Name == "" {
			models[i].Name = models[i].ID
		}
	}
	writeJSON(w, map[string]any{"models": models})
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Root string `json:"root"`
		// Mode optionally starts the session in a permission mode the user
		// picked on the tab before it had a session.
		Mode string `json:"mode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	root := body.Root
	if root == "" {
		root = s.cfg.Root
	}
	sess := session.New(root)
	// A mode picked on the tab wins; otherwise start in the user's default.
	if governor.ValidMode(body.Mode) {
		sess.SetMode(body.Mode)
	} else {
		s.mu.Lock()
		sess.SetMode(string(s.defaultModeLocked()))
		s.mu.Unlock()
	}
	s.addSession(sess)

	writeJSON(w, map[string]any{"id": sess.ID, "root": root, "project_id": sess.ProjectID, "mode": string(sessionMode(sess)), "llm": sess.CurrentLLM()})
}

// addSession puts a new session among the open ones: grouped, registered, saved
// and tracked.
func (s *Server) addSession(sess *session.Session) *sessionState {
	// Group under the project that owns this folder (creating one if needed).
	sess.ProjectID = s.projects.ensureForRoot(sess.Root).ID
	st := s.register(sess)
	// Persist immediately: the id is added to the open list below, and boot
	// resumes every open id, so the file must exist even if the user never
	// sends a message before quitting.
	sess.Save(sessionDir())
	s.trackSession(sess.ID, true)
	return st
}

// openFrom opens a new session on behalf of from's agent, in from's mode and on
// its model, and starts it on its first message. The UI adds it to the sidebar
// on "session_opened".
func (s *Server) openFrom(from *sessionState, a tools.OpenSessionArgs) string {
	sess := session.New(a.Folder)
	sess.SetTitle(a.Title)
	sess.AutoTitle(a.Message)
	sess.SetMode(string(sessionMode(from.sess)))
	sess.SetLLM(from.sess.CurrentLLM())
	st := s.addSession(sess)

	title := sess.CurrentTitle()
	from.sess.AddOpened(title + "\n" + a.Message)
	run := st.deliver(session.Prompt{Text: a.Message})
	events.broadcast(agent.Event{Type: "session_opened", SessionID: sess.ID, Title: title, Root: sess.Root, Text: a.Message})
	if run != nil {
		go st.runDetached(run)
	}
	return title
}

// maxSubagentDepth bounds how deep delegation can nest. The orchestrator is
// depth 0 and may spawn workers; a worker (depth 1) may not spawn further
// workers, which keeps a runaway model from fanning out without limit.
const maxSubagentDepth = 1

// subagentRunner executes delegated work for a session's subagents. It runs a
// nested agent loop with the same provider, tools and governor as the parent,
// in its own throwaway session, and streams the subagent's own progress to the
// UI so the bridge shows it working rather than just flipping state.
//
// It deliberately builds a CHILD agent rather than reusing the parent's: the
// parent's tool registry carries a depth-0 subagent tool, so sharing it would
// let a worker spawn its own workers and defeat the depth guard.
type subagentRunner struct {
	subs     *orchestrator.Manager
	sess     *session.Session
	host     agent.ToolHost
	todoTool tools.Tool
	broker   *broker

	// mu guards the backend fields (rebound by applyConfig while runs may be
	// in flight) and the background-run cancel table.
	mu     sync.Mutex
	client *provider.Client
	cc     *claudecode.Runner
	model  string
	gov    *governor.Governor
	// instr is the user's global instruction file, inherited from the server so
	// subagents follow the same rules as the orchestrator.
	instr *agent.InstructionFile
	// bg holds the cancel func of every subagent started in the background
	// via POST /subagents, keyed by subagent id.
	bg map[string]context.CancelFunc
}

// setBackend rebinds the provider/model used by subsequent runs.
func (r *subagentRunner) setBackend(client *provider.Client, cc *claudecode.Runner, model string, gov *governor.Governor) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.client, r.cc, r.model, r.gov = client, cc, model, gov
}

// setInstructions rebinds the global instruction file used by future workers,
// so a subagent follows the same house rules as the orchestrator.
func (r *subagentRunner) setInstructions(instr *agent.InstructionFile) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.instr = instr
}

// RunSubagent runs the delegated task to completion and returns its final text.
// The subagent tool calls it from a background goroutine, so it usually runs
// after the orchestrator's tool call (often its whole turn) has returned.
// Forwarding the child's tokens would paint them into the main chat as if the
// orchestrator said them, so only board snapshots go out; the full transcript
// is recorded for the operator view.
func (r *subagentRunner) RunSubagent(ctx context.Context, id, name, task string) (string, error) {
	return r.run(ctx, id, name, task, false)
}

// Start runs a subagent in the background, detached from any request or turn.
// The board is moved to running immediately and to done / failed when the work
// ends; every change is broadcast as a "subagents" event. The child's chat
// events are not forwarded, since no parent turn is running to own them — the
// transcript is still recorded for the operator view.
func (r *subagentRunner) Start(id, name, task string) {
	ctx, cancel := context.WithCancel(context.Background())
	r.mu.Lock()
	if r.bg == nil {
		r.bg = map[string]context.CancelFunc{}
	}
	r.bg[id] = cancel
	r.mu.Unlock()

	r.subs.SetState(id, orchestrator.StateRunning)
	go func() {
		defer func() {
			r.mu.Lock()
			delete(r.bg, id)
			r.mu.Unlock()
			cancel()
			events.broadcastSubagentSnapshot(r.sess.ID, r.subs.Snapshot())
		}()
		_, err := r.run(ctx, id, name, task, false)
		if err != nil {
			r.subs.Finish(id, orchestrator.StateFailed)
			if ctx.Err() == nil {
				r.subs.Append(id, orchestrator.Message{Role: "assistant", Text: "error: " + err.Error()})
			}
			return
		}
		r.subs.Finish(id, orchestrator.StateDone)
	}()
}

// Stop cancels a background run, if one is in flight for id.
func (r *subagentRunner) Stop(id string) {
	r.mu.Lock()
	cancel := r.bg[id]
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// StopAll cancels every background run (the session is closing).
func (r *subagentRunner) StopAll() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, cancel := range r.bg {
		cancel()
	}
}

// run executes the nested agent loop. forward controls whether the child's
// streamed events reach the chat; when false only board snapshots are sent.
func (r *subagentRunner) run(ctx context.Context, id, name, task string, forward bool) (string, error) {
	r.mu.Lock()
	client, cc, model, gov, instr := r.client, r.cc, r.model, r.gov, r.instr
	r.mu.Unlock()

	// A dedicated session keeps the subagent's scratch work out of the parent
	// transcript while still sharing the project root.
	child := session.New(r.sess.Root)
	child.SetTitle(name)
	tools.OpenSubagentJS(r.sess.ID, child.ID)
	defer tools.CloseJS(child.ID)

	// Build the child's own tool registry: same capabilities as the parent,
	// but with a subagent tool pinned at the depth limit so this worker cannot
	// delegate further.
	reg := tools.NewRegistry()
	reg.Add(r.todoTool)
	sub := tools.NewSubagentTool(r.subs)
	sub.Depth = 1
	sub.MaxDepth = maxSubagentDepth
	reg.Add(sub)

	childAgent := &agent.Agent{Tools: reg, Instructions: instr}
	childAgent.Configure(client, model, gov)
	childAgent.SetClaude(cc)
	childAgent.Host = r.host
	childAgent.SetBroker(r.broker)
	// A subagent runs inside the orchestrator's turn, so it must never block
	// waiting for a human approval — nobody can answer until the turn ends.
	// Blocked actions come back as tool errors and the worker adapts.
	childAgent.NoEscalation = true

	// The nested loop appends assistant messages itself, so here we only tag
	// events with the parent session id (so the bridge attributes them) and
	// forward them. "done" is suppressed because the parent turn is still
	// running and must not be flipped to idle by a subagent finishing.
	// Record the subagent's own turns so the operator view can show what it
	// did. Tokens are coalesced per assistant message so the transcript stays
	// readable rather than one row per streamed chunk.
	r.subs.Append(id, orchestrator.Message{Role: "user", Text: task})
	pending := ""
	flush := func() {
		if pending != "" {
			r.subs.Append(id, orchestrator.Message{Role: "assistant", Text: pending})
			pending = ""
		}
	}

	emit := func(ev agent.Event) {
		ev.SessionID = r.sess.ID
		switch ev.Type {
		case "token":
			pending += ev.Text
		case "tool_call":
			flush()
			r.subs.Append(id, orchestrator.Message{Role: "tool", Tool: ev.Tool, Args: ev.Args})
			if !forward {
				// Nudge the board so the tile reflects activity.
				events.broadcastSubagentSnapshot(r.sess.ID, r.subs.Snapshot())
			}
		case "done":
			return
		}
		if forward {
			events.broadcast(ev)
		}
	}

	err := childAgent.Run(ctx, child, task, emit)
	flush()
	out := child.LastAssistant()
	if strings.TrimSpace(out) == "" {
		out = "(no output)"
	}
	r.subs.SetResult(id, out)
	return out, err
}

// register builds the agent stack for a session and stores it.
func (s *Server) register(sess *session.Session) *sessionState {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Pin the session's own model wiring on first registration, captured from
	// the current global settings. A brand-new session therefore starts on the
	// latest model the user set, then keeps its own choice independently of
	// other sessions. A session loaded from disk already carries its pinned
	// choice (or none, if it predates LLM settings, in which case it adopts the
	// current global template once).
	if sess.CurrentLLM() == nil {
		llm := s.llmFromConfig()
		sess.SetLLM(&llm)
	}
	client, cc, model, gov := s.backend(sess)
	reg := tools.NewRegistry()
	// The todo tool mutates this session's task list, so it is bound per session.
	reg.Add(tools.NewTodoTool(sess))
	reg.Add(tools.NewRecallTool(sess))
	// The subagent manager is the orchestration board for this session; the
	// tool drives it and the command bridge renders it. It must exist before
	// the tool that mutates it is registered.
	subs := orchestrator.NewManager(sess.ID)
	// Background shell jobs (run_in_background, or moved there by "send now")
	// belong to the session; the job tool reads and stops them.
	jobs := tools.NewJobs()
	reg.Add(tools.NewJobTool(jobs))
	ag := &agent.Agent{Tools: reg, Host: s.mcp, Jobs: jobs, Instructions: agent.LoadInstructions()}
	ag.Configure(client, model, gov)
	ag.SetClaude(cc)
	ag.Window = func(ctx context.Context) int {
		backend := s.backendName(sess)
		_, model, _ := ag.Current()
		return s.contextWindow(ctx, backend, model)
	}
	st := &sessionState{sess: sess, agent: ag, permit: newBroker(), subs: subs}
	// The js tool's background jobs show in the UI and wake this session
	// when they end unseen.
	ag.LocJobs = st.locJobHost

	// The subagent tool needs a runner before it can execute delegated work.
	// The runner reuses this session's provider, tools and governor, but runs
	// each subagent in its own throwaway session at depth 1, so a worker cannot
	// delegate further.
	runner := &subagentRunner{
		subs:     subs,
		sess:     sess,
		host:     s.mcp,
		todoTool: tools.NewTodoTool(sess),
		broker:   st.permit,
		// Same instruction file as the orchestrator, so delegated work follows
		// the user's house rules too.
		instr: ag.Instructions,
	}
	runner.setBackend(client, cc, model, gov)
	st.runner = runner
	subTool := tools.NewSubagentTool(subs)
	subTool.Runner = runner
	subTool.Depth = 0
	subTool.MaxDepth = maxSubagentDepth
	// Workers finish in the background, so repaint the bridge when they do.
	subTool.OnChange = func() { s.broadcastSubagents(st) }
	reg.Add(subTool)
	st.subTool = subTool
	st.openTool = &tools.OpenSessionTool{Open: func(a tools.OpenSessionArgs) (string, error) {
		return s.openFrom(st, a), nil
	}}
	reg.Add(st.openTool)

	ag.SetBroker(st.permit)
	ag.SetSubagents(subs)
	// The agent drains this session's queue at the start of each round: every
	// message the user sent while a turn was running is folded in together.
	ag.DrainQueue = func() []session.Prompt {
		st.mu.Lock()
		defer st.mu.Unlock()
		if len(st.queue) == 0 {
			return nil
		}
		out := st.queue
		st.queue = nil
		return out
	}
	ag.Requeue = func(p session.Prompt) {
		st.mu.Lock()
		st.queue = append(st.queue, p)
		st.mu.Unlock()
	}
	s.sessions[sess.ID] = st
	s.lastID = sess.ID
	tools.OpenJS(sess.ID)
	return st
}

// shutdown stops everything a session runs, when its tab is closed or the
// session is deleted: the turn, subagents, background jobs and JS contexts.
// Call it without s.mu.
func (st *sessionState) shutdown() {
	st.mu.Lock()
	st.closed = true
	st.queue = nil
	if st.cancel != nil {
		st.cancel()
	}
	st.mu.Unlock()
	st.permit.cancelAll()
	st.subTool.StopAll()
	st.runner.StopAll()
	st.agent.Jobs.KillAll()
	tools.CloseJS(st.sess.ID)
}

// handleSessions lists stored sessions (newest activity first) plus the
// projects they belong to.
func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{
		"sessions": session.List(sessionDir()),
		"open":     s.openSessions(),
		"projects": s.projects.list(),
	})
}

// handleResume loads a saved session and re-registers it, restoring its
// transcript so the user can continue where they left off.
func (s *Server) handleResume(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID   string `json:"id"`
		Root string `json:"root"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// A session that is already loaded may have a turn in flight. Re-loading it
	// from disk and re-registering would orphan that turn: /status, /cancel and
	// /permission would all resolve to a fresh idle state, so the UI would show
	// nothing running, Stop would do nothing and a pending approval could never
	// be answered. Reuse the live state instead (its in-memory transcript is
	// also newer than the file, which trails a running turn).
	s.mu.Lock()
	st := s.sessions[body.ID]
	s.mu.Unlock()
	if st == nil {
		sess, err := session.Load(sessionDir(), body.ID)
		if err != nil {
			http.Error(w, "session not found", http.StatusNotFound)
			return
		}
		if body.Root != "" {
			sess.Root = body.Root
		}
		if sess.ProjectID == "" {
			sess.ProjectID = s.projects.ensureForRoot(sess.Root).ID
		}
		// A turn cut off by quitting (or a crash) comes back as far as it got,
		// and waits for the user.
		if sess.Settle() {
			sess.Save(sessionDir())
		}
		// The session's permission mode (YOLO included) is restored as saved,
		// so a session reopened after a restart keeps the mode it was left in.
		st = s.register(sess)
	}
	s.trackSession(st.sess.ID, true)

	st.mu.Lock()
	running := st.running
	var pending *agent.Event
	if st.pending != nil {
		cp := *st.pending
		pending = &cp
	}
	queue := queueTexts(st.queue)
	st.mu.Unlock()

	sess := st.sess
	writeJSON(w, map[string]any{
		"id":          sess.ID,
		"root":        sess.Root,
		"title":       sess.CurrentTitle(),
		"project_id":  sess.ProjectID,
		"last_active": sess.LastActiveAt(),
		"mode":        string(sessionMode(sess)),
		"llm":         sess.CurrentLLM(),
		"messages":    sess.Snapshot(),
		"audit":       sess.AuditSnapshot(),
		"asks":        sess.AsksSnapshot(),
		"todos":       sess.TodosSnapshot(),
		"running":     running,
		"pending":     pending,
		"queue":       queue,
	})
}

// handleRename sets a session's title and persists it.
func (s *Server) handleRename(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SessionID string `json:"session_id"`
		Title     string `json:"title"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	sess, err := session.Load(sessionDir(), body.SessionID)
	if err != nil {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}
	sess.SetTitle(body.Title)
	if err := sess.Save(sessionDir()); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if st, _ := s.getState(body.SessionID); st != nil {
		st.sess.SetTitle(body.Title)
	}
	writeJSON(w, map[string]any{"ok": true})
}

// handleArchive moves a session between active and archived (recoverable).
func (s *Server) handleArchive(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SessionID string `json:"session_id"`
		Archived  *bool  `json:"archived"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	archived := true
	if body.Archived != nil {
		archived = *body.Archived
	}
	if err := session.Archive(sessionDir(), body.SessionID, archived); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "archived": archived})
}

// handleDelete permanently removes a session (not recoverable).
func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SessionID string `json:"session_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// Drop it from the open list and tear down any live state first.
	s.trackSession(body.SessionID, false)
	s.mu.Lock()
	st := s.sessions[body.SessionID]
	s.mu.Unlock()
	if st != nil {
		st.shutdown()
	}
	s.mu.Lock()
	delete(s.sessions, body.SessionID)
	if s.lastID == body.SessionID {
		s.lastID = ""
	}
	s.mu.Unlock()
	if err := session.Delete(sessionDir(), body.SessionID); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// handleProjects lists projects and groups their sessions.
func (s *Server) handleProjects(w http.ResponseWriter, r *http.Request) {
	metas := session.List(sessionDir())
	writeJSON(w, map[string]any{
		"projects": s.projects.list(),
		"sessions": metas,
	})
}

// handleSearch full-text searches session titles and transcripts (?q=...).
// Live sessions are searched in memory so turns not yet saved still match.
func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	live := make([]*session.Session, 0, len(s.sessions))
	for _, st := range s.sessions {
		live = append(live, st.sess)
	}
	s.mu.Unlock()
	writeJSON(w, map[string]any{"hits": session.Search(sessionDir(), r.URL.Query().Get("q"), live)})
}

// handleProject creates or updates a project (name, notes, pinned context).
func (s *Server) handleProject(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		ID     string   `json:"id"`
		Name   string   `json:"name"`
		Root   string   `json:"root"`
		Notes  *string  `json:"notes"`
		Pinned []string `json:"pinned"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var p Project
	if body.ID != "" {
		existing, ok := s.projects.byID(body.ID)
		if !ok {
			http.Error(w, "project not found", http.StatusNotFound)
			return
		}
		p = existing
	} else if body.Root != "" {
		if existing, ok := s.projects.byRoot(body.Root); ok {
			p = existing
		} else {
			p = Project{ID: newToken(), Root: body.Root, Name: filepath.Base(body.Root)}
		}
	} else {
		http.Error(w, "id or root required", http.StatusBadRequest)
		return
	}
	if body.Name != "" {
		p.Name = body.Name
	}
	if body.Root != "" {
		p.Root = body.Root
	}
	if body.Notes != nil {
		p.Notes = *body.Notes
	}
	if body.Pinned != nil {
		p.Pinned = body.Pinned
	}
	p = s.projects.upsert(p)
	writeJSON(w, p)
}

// openSessions returns the ids the app had open last time. Ids whose session
// file no longer exists are dropped so a crash mid-creation (or a deleted file)
// can never leave boot trying to resume a ghost session.
func (s *Server) openSessions() []string {
	s.mu.Lock()
	ids := append([]string(nil), s.store.OpenSessions...)
	s.mu.Unlock()
	out := ids[:0]
	for _, id := range ids {
		if _, err := os.Stat(filepath.Join(sessionDir(), id+".json")); err == nil {
			out = append(out, id)
		}
	}
	return out
}

// trackSession records/removes ids in the persistent open list.
func (s *Server) trackSession(id string, open bool) {
	s.mu.Lock()
	if open {
		for _, x := range s.store.OpenSessions {
			if x == id {
				s.mu.Unlock()
				return
			}
		}
		s.store.OpenSessions = append(s.store.OpenSessions, id)
	} else {
		for i, x := range s.store.OpenSessions {
			if x == id {
				s.store.OpenSessions = append(s.store.OpenSessions[:i], s.store.OpenSessions[i+1:]...)
				break
			}
		}
	}
	store := s.store
	s.mu.Unlock()
	saveSettings(store)
}

func (s *Server) handleClose(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SessionID string `json:"session_id"`
	}
	json.NewDecoder(r.Body).Decode(&body)
	st, id := s.getState(body.SessionID)
	if st != nil {
		st.shutdown()
		st.sess.Save(sessionDir())
	}
	s.mu.Lock()
	delete(s.sessions, id)
	if s.lastID == id {
		s.lastID = ""
	}
	s.mu.Unlock()
	s.trackSession(id, false)
	writeJSON(w, map[string]any{"ok": true})
}

func (s *Server) handleMessage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Text      string          `json:"text"`
		Images    []session.Image `json:"images"`
		SessionID string          `json:"session_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxMessageBytes)).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	st, _ := s.getState(body.SessionID)
	if st == nil {
		http.Error(w, "no session", http.StatusBadRequest)
		return
	}
	if err := validateImages(body.Images); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	prompt := session.Prompt{Text: body.Text, Images: body.Images}
	if prompt.Empty() {
		http.Error(w, "empty message", http.StatusBadRequest)
		return
	}

	// This is the only way in for the user's own words, so what they asked for
	// is judged from what is logged here.
	st.sess.AddSaid(body.Text)
	run := st.deliver(prompt)
	if run == nil {
		st.persist()
		events.broadcast(agent.Event{Type: "queued", SessionID: st.sess.ID, Text: body.Text})
		writeJSON(w, map[string]any{"ok": true, "queued": true})
		return
	}
	if err := run(); err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// deliver gives the session a message. If it is idle, the turn is marked
// running and run plays it to its end. If it is mid-turn, run is nil and the
// message waits in the queue: the running agent loop drains the whole queue at
// its next round, so all messages queued here are picked up together in one go,
// with no restart needed. A closed session drops the message.
func (st *sessionState) deliver(prompt session.Prompt) (run func() error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed {
		return nil
	}
	if st.running {
		st.queue = append(st.queue, prompt)
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	st.cancel = cancel
	st.running = true
	// Auto-title from the first user message (rename overrides it later).
	if strings.TrimSpace(prompt.Text) != "" {
		st.sess.AutoTitle(prompt.Text)
	} else {
		st.sess.AutoTitle("Image")
	}
	return func() error { return runTurn(ctx, st, prompt) }
}

// runDetached plays a turn no request is waiting on, so nobody else would tell
// the UI that it ended early.
func (st *sessionState) runDetached(run func() error) {
	if err := run(); err != nil {
		events.broadcast(agent.Event{Type: "done", SessionID: st.sess.ID})
	}
}

// wake delivers a message the user didn't type (a background job of the js
// tool ended) as if they had: folded into the running turn's next round, or,
// when the session is idle, starting a turn of its own.
func wake(st *sessionState, text string) {
	run := st.deliver(session.Prompt{Text: text})
	if run == nil {
		return // queued: the "user" event comes when the agent drains it
	}
	// The UI didn't render this message itself: the "user" event adds the
	// bubble and marks the tab busy.
	events.broadcast(agent.Event{Type: "user", SessionID: st.sess.ID, Text: text})
	st.runDetached(run)
}

// runTurn runs prompt, then every message queued meanwhile, until the queue
// is empty; st.running must already be set (with st.cancel for ctx). It
// returns the error that ended the turn early, if any.
func runTurn(ctx context.Context, st *sessionState, prompt session.Prompt) error {
	sid := st.sess.ID
	record, stopSaving := st.autosave()
	emit := func(ev agent.Event) {
		ev.SessionID = sid
		record(ev)
		st.mu.Lock()
		switch ev.Type {
		case "permission_request", "question":
			p := ev
			st.pending = &p
		case "tool_result", "done", "error", "answered":
			st.pending = nil
		}
		st.mu.Unlock()
		// "done" is emitted by the server only once the whole queue has drained,
		// so suppress the per-run done the agent would otherwise send: a message
		// queued in the gap after the final drain must not see the UI flip to
		// idle before its turn has started.
		if ev.Type == "done" {
			return
		}
		events.broadcast(ev)
	}

	err := st.agent.RunPrompt(ctx, st.sess, prompt, emit)

	// Queued messages that raced in after the agent's final drain get their own
	// run; the agent pulls the whole queue into that run's first round. Finalize
	// under the lock so a message arriving exactly now starts a fresh turn
	// instead of vanishing into one that is already over.
	for err == nil && ctx.Err() == nil {
		st.mu.Lock()
		if len(st.queue) == 0 {
			st.running = false
			st.cancel = nil
			st.pending = nil
			// Broadcast "done" before releasing the lock so a /message that
			// starts a fresh turn cannot emit its first event ahead of it.
			events.broadcast(agent.Event{Type: "done", SessionID: sid})
			st.mu.Unlock()
			st.permit.cancelAll()
			stopSaving()
			// A /message may already have started the next turn, whose draft
			// must survive; that turn saves itself.
			st.mu.Lock()
			if !st.running {
				st.sess.ClearDraft()
				st.sess.SetQueued(nil)
			}
			st.mu.Unlock()
			st.sess.Touch()
			st.sess.Save(sessionDir())
			return nil
		}
		next := st.queue[0]
		st.queue = st.queue[1:]
		st.mu.Unlock()
		events.broadcast(agent.Event{Type: "user", SessionID: sid, Text: next.Text, Images: next.Images})
		err = st.agent.RunPrompt(ctx, st.sess, next, emit)
	}
	if err == nil {
		err = ctx.Err()
	}

	stopSaving()
	st.mu.Lock()
	// Keep what was streamed before the stop or error, before a new turn can
	// start. The queue is dropped, as the UI shows.
	st.sess.SetQueued(nil)
	st.sess.Settle()
	st.running = false
	st.cancel = nil
	st.queue = nil
	st.pending = nil
	st.mu.Unlock()
	st.permit.cancelAll()
	st.sess.Touch()
	st.sess.Save(sessionDir())
	return err
}

// handleStatus reports the live state of a session so the UI can reconcile
// after a missed or reconnected event stream: whether the agent is running,
// any approval request it is currently blocked on, and any messages queued for
// the next round.
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	st, _ := s.getState(r.URL.Query().Get("session_id"))
	if st == nil {
		http.Error(w, "no session", http.StatusBadRequest)
		return
	}
	st.mu.Lock()
	running := st.running
	pending := st.pending
	queue := queueTexts(st.queue)
	jobs := append([]tools.LocJob{}, st.ljobs...)
	st.mu.Unlock()
	var p *agent.Event
	if pending != nil {
		cp := *pending
		p = &cp
	}
	writeJSON(w, map[string]any{"running": running, "pending": p, "queue": queue, "jobs": jobs})
}

// handleSubagents is the orchestrator board: it lists the session's subagents
// grouped into the current / paused / done sections the command bridge renders,
// and accepts the lifecycle mutations the UI can perform on them.
//
// GET  /subagents?session_id=…            → the grouped snapshot
// POST /subagents {action, ...}           → spawn | pause | resume | state |
//
//	progress | remove
//
// spawn with a non-empty task and no explicit state executes the task in the
// background (state goes running → done/failed, streamed as "subagents"
// events); spawn with an explicit state only records it on the board.
func (s *Server) handleSubagents(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		st, _ := s.getState(r.URL.Query().Get("session_id"))
		if st == nil {
			http.Error(w, "no session", http.StatusBadRequest)
			return
		}
		// ?id=<subagent> returns that worker's own transcript, which is what
		// the operator view opens.
		if id := r.URL.Query().Get("id"); id != "" {
			msgs, result, ok := st.subs.Transcript(id)
			if !ok {
				http.Error(w, "subagent not found", http.StatusNotFound)
				return
			}
			sub, _ := st.subs.Get(id)
			writeJSON(w, map[string]any{
				"id": id, "name": sub.Name, "role": sub.Role, "task": sub.Task,
				"state": sub.State, "done": sub.Done, "total": sub.Total,
				"tokens": sub.Tokens, "messages": msgs, "result": result,
			})
			return
		}
		writeJSON(w, st.subs.Snapshot())
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}

	var body struct {
		SessionID string `json:"session_id"`
		Action    string `json:"action"`
		ID        string `json:"id"`
		Name      string `json:"name"`
		Role      string `json:"role"`
		Task      string `json:"task"`
		State     string `json:"state"`
		Done      int    `json:"done"`
		Total     int    `json:"total"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	st, _ := s.getState(body.SessionID)
	if st == nil {
		http.Error(w, "no session", http.StatusBadRequest)
		return
	}

	ok := false
	var spawnedID string
	switch body.Action {
	case "spawn":
		if strings.TrimSpace(body.Name) == "" {
			http.Error(w, "name is required", http.StatusBadRequest)
			return
		}
		spawnedID = st.subs.Spawn(body.Name, body.Role, body.Task)
		switch {
		case body.State != "":
			// An explicit state is a pure board edit: record it, don't run.
			st.subs.SetState(spawnedID, orchestrator.State(body.State))
		case strings.TrimSpace(body.Task) != "":
			// A task with no explicit state means "go do it": execute the
			// work in the background and return immediately.
			st.runner.Start(spawnedID, body.Name, body.Task)
		}
		ok = true
	case "pause":
		ok = st.subs.Pause(body.ID)
	case "resume":
		ok = st.subs.Resume(body.ID)
	case "state":
		ok = st.subs.SetState(body.ID, orchestrator.State(body.State))
		// Marking a background worker done/failed by hand stops its run.
		if ok && !orchestrator.State(body.State).Active() {
			st.runner.Stop(body.ID)
			if st.subTool != nil {
				st.subTool.Stop(body.ID)
			}
		}
	case "progress":
		ok = st.subs.Progress(body.ID, body.Done, body.Total)
	case "remove":
		st.runner.Stop(body.ID)
		if st.subTool != nil {
			st.subTool.Stop(body.ID)
		}
		ok = st.subs.Remove(body.ID)
	case "dismiss":
		// Hide from the inbox, keep on the board. No id clears the inbox.
		if body.ID == "" {
			st.subs.DismissAll()
			ok = true
		} else {
			ok = st.subs.Dismiss(body.ID)
		}
	default:
		http.Error(w, "unknown action", http.StatusBadRequest)
		return
	}
	if !ok {
		http.Error(w, "subagent not found", http.StatusNotFound)
		return
	}

	// Push the new board to every connected client so the three sections
	// re-render without a poll.
	s.broadcastSubagents(st)
	resp := map[string]any{"ok": true, "subagents": st.subs.Snapshot()}
	if spawnedID != "" {
		resp["id"] = spawnedID
	}
	writeJSON(w, resp)
}

// broadcastSubagents emits the current board as an SSE event.
func (s *Server) broadcastSubagents(st *sessionState) {
	events.broadcastSubagentSnapshot(st.sess.ID, st.subs.Snapshot())
}

// handleQueue removes a queued message by text (first match) or clears the
// whole queue when no text is given. This lets the user retract something they
// queued before the agent folds it into the next round.
//
// With action "now" it instead asks the running turn to take the queue right
// away ("send now"): a running shell command moves to the background, calls not
// yet started are skipped, and the queued messages reach the model at once.
func (s *Server) handleQueue(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SessionID string `json:"session_id"`
		Text      string `json:"text"`
		Action    string `json:"action"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	st, _ := s.getState(body.SessionID)
	if st == nil {
		http.Error(w, "no session", http.StatusBadRequest)
		return
	}
	if body.Action == "now" {
		st.mu.Lock()
		// Only nudge a live turn that still has something to deliver;
		// otherwise a stray interjection would skip the next tool call.
		nudge := st.running && len(st.queue) > 0
		queue := queueTexts(st.queue)
		st.mu.Unlock()
		if nudge {
			st.agent.Interject()
		}
		writeJSON(w, map[string]any{"ok": true, "interjected": nudge, "queue": queue})
		return
	}
	st.mu.Lock()
	if body.Text == "" {
		for _, q := range st.queue {
			st.sess.Unsay(q.Text)
		}
		st.queue = nil
	} else {
		for i, q := range st.queue {
			if q.Text == body.Text {
				st.queue = append(st.queue[:i], st.queue[i+1:]...)
				st.sess.Unsay(q.Text)
				break
			}
		}
	}
	queue := queueTexts(st.queue)
	st.mu.Unlock()
	writeJSON(w, map[string]any{"ok": true, "queue": queue})
}

// queueTexts lists the text of each queued prompt, which is how the UI matches
// its pending bubbles.
func queueTexts(q []session.Prompt) []string {
	out := make([]string, 0, len(q))
	for _, p := range q {
		out = append(out, p.Text)
	}
	return out
}

// Image attachment limits. The UI downscales pastes well below these; they
// only guard against runaway payloads.
const (
	maxImages       = 10
	maxImageBytes   = 8 << 20 // decoded bytes per image
	maxMessageBytes = 120 << 20
)

// validateImages checks pasted attachments: a supported image type and valid,
// bounded base64 data.
func validateImages(imgs []session.Image) error {
	if len(imgs) > maxImages {
		return fmt.Errorf("too many images (max %d)", maxImages)
	}
	for i, img := range imgs {
		switch img.MediaType {
		case "image/png", "image/jpeg", "image/gif", "image/webp":
		default:
			return fmt.Errorf("image %d: unsupported type %q", i+1, img.MediaType)
		}
		n, err := base64.StdEncoding.DecodeString(img.Data)
		if err != nil {
			return fmt.Errorf("image %d: invalid base64", i+1)
		}
		if len(n) > maxImageBytes {
			return fmt.Errorf("image %d: too large (max %d MB)", i+1, maxImageBytes>>20)
		}
	}
	return nil
}

func (s *Server) handlePermission(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID        string `json:"id"`
		Allow     bool   `json:"allow"`
		Remember  bool   `json:"remember"`
		SessionID string `json:"session_id"`
		Scope     string `json:"scope"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	st, _ := s.getState(body.SessionID)
	if st == nil {
		http.Error(w, "no session", http.StatusBadRequest)
		return
	}
	ok := st.permit.resolve(body.ID, agent.PermitResponse{Allow: body.Allow, Remember: body.Remember, Scope: body.Scope})
	writeJSON(w, map[string]any{"ok": ok})
}

// handleAnswer delivers the user's replies to an ask_user question set: one
// answer per question, in order (choices are the option labels picked, text a
// free-form answer or note). dismissed tells the model the user skipped it all.
func (s *Server) handleAnswer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		ID        string         `json:"id"`
		SessionID string         `json:"session_id"`
		Answers   []tools.Answer `json:"answers"`
		Dismissed bool           `json:"dismissed"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	st, _ := s.getState(body.SessionID)
	if st == nil {
		http.Error(w, "no session", http.StatusBadRequest)
		return
	}
	var resp agent.PermitResponse
	if !body.Dismissed {
		resp.Answers = body.Answers
	}
	ok := st.permit.resolve(body.ID, resp)
	writeJSON(w, map[string]any{"ok": ok})
}

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SessionID string `json:"session_id"`
	}
	json.NewDecoder(r.Body).Decode(&body)
	st, _ := s.getState(body.SessionID)
	if st != nil {
		st.mu.Lock()
		if st.cancel != nil {
			st.cancel()
		}
		st.pending = nil
		st.mu.Unlock()
		st.permit.cancelAll()
	}
	writeJSON(w, map[string]any{"ok": true})
}

// handleFile returns the current on-disk content of a file in the project so
// the UI can show what a write/edit produced without polluting the transcript.
func (s *Server) handleFile(w http.ResponseWriter, r *http.Request) {
	st, _ := s.getState(r.URL.Query().Get("session_id"))
	if st == nil {
		http.Error(w, "no session", http.StatusBadRequest)
		return
	}
	rel := r.URL.Query().Get("path")
	abs, err := tools.ResolvePath(st.agent.Root(), rel)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f, err := os.Open(abs)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	defer f.Close()
	if r.URL.Query().Get("raw") == "1" {
		serveRawFile(w, f, abs)
		return
	}
	const max = 512 << 10
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	truncated := false
	if len(b) > max {
		b = b[:max]
		truncated = true
	}
	writeJSON(w, map[string]any{"path": rel, "content": string(b), "truncated": truncated})
}

// serveRawFile streams a file's bytes so the UI can show images inline (it
// fetches them with the auth header and wraps the result in a blob URL). The
// response is locked down so it can never execute as a page of this origin.
func serveRawFile(w http.ResponseWriter, f *os.File, abs string) {
	const max = 32 << 20
	if fi, err := f.Stat(); err == nil {
		if fi.IsDir() {
			http.Error(w, "is a directory", http.StatusBadRequest)
			return
		}
		if fi.Size() > max {
			http.Error(w, "file too large", http.StatusRequestEntityTooLarge)
			return
		}
	}
	b, err := io.ReadAll(io.LimitReader(f, max))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	ct := mime.TypeByExtension(strings.ToLower(filepath.Ext(abs)))
	if ct == "" {
		ct = http.DetectContentType(b)
	}
	h := w.Header()
	h.Set("Content-Type", ct)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	h.Set("Cache-Control", "no-store")
	w.Write(b)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func sessionDir() string {
	home, err := osUserConfigDir()
	if err != nil || home == "" {
		return ".blocks"
	}
	return fmt.Sprintf("%s/sessions", home)
}
