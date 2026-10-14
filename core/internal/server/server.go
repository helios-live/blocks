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

	"github.com/alex/blocks/core/internal/agent"
	"github.com/alex/blocks/core/internal/claudecode"
	"github.com/alex/blocks/core/internal/governor"
	"github.com/alex/blocks/core/internal/orchestrator"
	"github.com/alex/blocks/core/internal/provider"
	"github.com/alex/blocks/core/internal/session"
	"github.com/alex/blocks/core/internal/tools"
	"github.com/alex/blocks/core/internal/web"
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
	Mode       string

	// Provider picks the model backend: providerOpenRouter or providerClaude
	// (Claude Code on the user's subscription). Claude has its own models and
	// a long-lived token from `claude setup-token`.
	Provider         string
	ClaudeToken      string
	ClaudeChatModel  string
	ClaudeJudgeModel string
}

const (
	providerOpenRouter = "openrouter"
	providerClaude     = "claude"
)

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
}

type Server struct {
	cfg   Config
	mux   *http.ServeMux
	token string

	mu       sync.Mutex
	sessions map[string]*sessionState
	lastID   string
	words    map[string][]string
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
		words:    map[string][]string{},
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
	if cfg.Mode == "" {
		s.cfg.Mode = s.store.Mode
	}
	if cfg.Provider == "" {
		s.cfg.Provider = s.store.Provider
	}
	if s.cfg.Provider != providerClaude {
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
	if !governor.ValidMode(s.cfg.Mode) {
		s.cfg.Mode = string(governor.ModeDefault)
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
	s.mux.HandleFunc("/subagents", s.auth(s.handleSubagents))
	s.mux.HandleFunc("/queue", s.auth(s.handleQueue))
	s.mux.HandleFunc("/events", s.auth(s.handleEvents))
	s.mux.HandleFunc("/permission", s.auth(s.handlePermission))
	s.mux.HandleFunc("/cancel", s.auth(s.handleCancel))
	s.mux.HandleFunc("/config", s.auth(s.handleConfig))
	s.mux.HandleFunc("/models", s.auth(s.handleModels))
	s.mux.HandleFunc("/completion", s.auth(s.handleCompletion))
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

// backend is the model wiring for the current config: the provider client,
// the Claude Code runner (nil on OpenRouter), the chat model, and the judge.
// Callers hold s.mu.
func (s *Server) backend(root string) (*provider.Client, *claudecode.Runner, string, *governor.Governor) {
	client := provider.NewClient(s.cfg.BaseURL, s.cfg.APIKey)
	gov := &governor.Governor{
		Root:   root,
		Strict: s.cfg.Strict,
		Mode:   governor.Mode(s.cfg.Mode),
		Judge:  &governor.LLMJudge{Client: client, Model: s.cfg.JudgeModel},
	}
	if s.cfg.Provider != providerClaude {
		return client, nil, chatModel(s.cfg.ChatModel, s.cfg.Nitro), gov
	}
	cc := &claudecode.Runner{Token: s.cfg.ClaudeToken}
	gov.Judge = &governor.LLMJudge{Client: cc, Model: s.cfg.ClaudeJudgeModel}
	return client, cc, s.cfg.ClaudeChatModel, gov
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
		s.mu.Lock()
		defer s.mu.Unlock()
		writeJSON(w, map[string]any{
			"api_key":            s.cfg.APIKey,
			"chat_model":         s.cfg.ChatModel,
			"judge_model":        s.cfg.JudgeModel,
			"theme":              s.cfg.Theme,
			"strict":             s.cfg.Strict,
			"nitro":              s.cfg.Nitro,
			"mode":               s.cfg.Mode,
			"provider":           s.cfg.Provider,
			"claude_token":       s.cfg.ClaudeToken,
			"claude_chat_model":  s.cfg.ClaudeChatModel,
			"claude_judge_model": s.cfg.ClaudeJudgeModel,
		})
		return
	}
	var body struct {
		APIKey     *string `json:"api_key"`
		ChatModel  string  `json:"chat_model"`
		JudgeModel string  `json:"judge_model"`
		Theme      string  `json:"theme"`
		Strict     *bool   `json:"strict"`
		Nitro      *bool   `json:"nitro"`
		Mode       string  `json:"mode"`

		Provider         string  `json:"provider"`
		ClaudeToken      *string `json:"claude_token"`
		ClaudeChatModel  string  `json:"claude_chat_model"`
		ClaudeJudgeModel string  `json:"claude_judge_model"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	// APIKey may be cleared by sending an explicit empty string; omitting it
	// leaves the stored key untouched (e.g. the Nitro toggle).
	if body.APIKey != nil {
		s.cfg.APIKey = *body.APIKey
		s.store.APIKey = *body.APIKey
	}
	// Models must be non-empty; ignore if empty to preserve existing value.
	if body.ChatModel != "" {
		s.cfg.ChatModel = body.ChatModel
		s.store.ChatModel = body.ChatModel
	}
	if body.JudgeModel != "" {
		s.cfg.JudgeModel = body.JudgeModel
		s.store.JudgeModel = body.JudgeModel
	}
	if body.Theme != "" {
		s.cfg.Theme = body.Theme
		s.store.Theme = body.Theme
	}
	if body.Strict != nil {
		s.cfg.Strict = *body.Strict
		s.store.Strict = *body.Strict
	}
	if body.Nitro != nil {
		s.cfg.Nitro = *body.Nitro
		s.store.Nitro = *body.Nitro
	}
	if governor.ValidMode(body.Mode) {
		s.cfg.Mode = body.Mode
		s.store.Mode = body.Mode
	}
	if body.Provider == providerOpenRouter || body.Provider == providerClaude {
		s.cfg.Provider = body.Provider
		s.store.Provider = body.Provider
	}
	if body.ClaudeToken != nil {
		s.cfg.ClaudeToken = strings.TrimSpace(*body.ClaudeToken)
		s.store.ClaudeToken = s.cfg.ClaudeToken
	}
	if body.ClaudeChatModel != "" {
		s.cfg.ClaudeChatModel = body.ClaudeChatModel
		s.store.ClaudeChatModel = body.ClaudeChatModel
	}
	if body.ClaudeJudgeModel != "" {
		s.cfg.ClaudeJudgeModel = body.ClaudeJudgeModel
		s.store.ClaudeJudgeModel = body.ClaudeJudgeModel
	}
	err := saveSettings(s.store)
	s.mu.Unlock()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// Rebind live sessions so a model change takes effect immediately, without
	// closing and reopening the tab. applyConfig takes s.mu itself, so the lock
	// above must already be released.
	s.applyConfig()
	writeJSON(w, map[string]any{"ok": true})
}

// applyConfig pushes the current config into every live session's agent and
// judge. Callers must not hold s.mu.
func (s *Server) applyConfig() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, st := range s.sessions {
		client, cc, model, gov := s.backend(st.agent.Root())
		st.agent.Configure(client, model, gov)
		st.agent.SetClaude(cc)
		st.runner.setBackend(client, cc, model, gov)
	}
}

// handleModels returns the provider's model catalogue for the Settings picker,
// cached briefly so opening Settings does not re-fetch on every click.
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	baseURL, apiKey := s.cfg.BaseURL, s.cfg.APIKey
	claude := s.cfg.Provider == providerClaude
	s.mu.Unlock()
	// Settings asks for the provider being picked, which may not be saved yet.
	if p := r.URL.Query().Get("provider"); p != "" {
		claude = p == providerClaude
	}
	if claude {
		writeJSON(w, map[string]any{"models": claudecode.Models})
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

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Root string `json:"root"`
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
	// Group under the project that owns this folder (creating one if needed).
	proj := s.projects.ensureForRoot(root)
	sess.ProjectID = proj.ID
	st := s.register(sess)
	// Persist immediately: the id is added to the open list below, and boot
	// resumes every open id, so the file must exist even if the user never
	// sends a message before quitting.
	st.sess.Save(sessionDir())
	s.trackSession(st.sess.ID, true)

	writeJSON(w, map[string]any{"id": sess.ID, "root": root, "project_id": proj.ID})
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

// run executes the nested agent loop. forward controls whether the child's
// streamed events reach the chat; when false only board snapshots are sent.
func (r *subagentRunner) run(ctx context.Context, id, name, task string, forward bool) (string, error) {
	r.mu.Lock()
	client, cc, model, gov := r.client, r.cc, r.model, r.gov
	r.mu.Unlock()

	// A dedicated session keeps the subagent's scratch work out of the parent
	// transcript while still sharing the project root.
	child := session.New(r.sess.Root)
	child.SetTitle(name)

	// Build the child's own tool registry: same capabilities as the parent,
	// but with a subagent tool pinned at the depth limit so this worker cannot
	// delegate further.
	reg := tools.NewRegistry()
	reg.Add(r.todoTool)
	sub := tools.NewSubagentTool(r.subs)
	sub.Depth = 1
	sub.MaxDepth = maxSubagentDepth
	reg.Add(sub)

	childAgent := &agent.Agent{Tools: reg, MaxSteps: 24}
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
	client, cc, model, gov := s.backend(sess.Root)
	reg := tools.NewRegistry()
	// The todo tool mutates this session's task list, so it is bound per session.
	reg.Add(tools.NewTodoTool(sess))
	// The subagent manager is the orchestration board for this session; the
	// tool drives it and the command bridge renders it. It must exist before
	// the tool that mutates it is registered.
	subs := orchestrator.NewManager(sess.ID)
	// Background shell jobs (run_in_background, or moved there by "send now")
	// belong to the session; the job tool reads and stops them.
	jobs := tools.NewJobs()
	reg.Add(tools.NewJobTool(jobs))
	ag := &agent.Agent{Tools: reg, Host: s.mcp, Jobs: jobs}
	ag.Configure(client, model, gov)
	ag.SetClaude(cc)
	st := &sessionState{sess: sess, agent: ag, permit: newBroker(), subs: subs}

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
	return st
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
	// also newer than the file, which is only saved at the end of a turn).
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
		"id":         sess.ID,
		"root":       sess.Root,
		"title":      sess.CurrentTitle(),
		"project_id": sess.ProjectID,
		"messages":   sess.Snapshot(),
		"audit":      sess.AuditSnapshot(),
		"todos":      sess.TodosSnapshot(),
		"running":    running,
		"pending":    pending,
		"queue":      queue,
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
	if st, ok := s.sessions[body.SessionID]; ok {
		if st.cancel != nil {
			st.cancel()
		}
		st.permit.cancelAll()
		st.agent.Jobs.KillAll()
		delete(s.sessions, body.SessionID)
	}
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
		st.mu.Lock()
		if st.cancel != nil {
			st.cancel()
		}
		st.mu.Unlock()
		st.permit.cancelAll()
		st.agent.Jobs.KillAll()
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

	st.mu.Lock()
	if st.running {
		// The agent is mid-turn: hold the message in the queue. The running
		// agent loop drains the whole queue at its next round, so all messages
		// queued here are picked up together in one go — no restart needed.
		st.queue = append(st.queue, prompt)
		st.mu.Unlock()
		events.broadcast(agent.Event{Type: "queued", SessionID: st.sess.ID, Text: body.Text})
		writeJSON(w, map[string]any{"ok": true, "queued": true})
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	st.cancel = cancel
	st.running = true
	st.mu.Unlock()

	sid := st.sess.ID
	// Auto-title from the first user message (rename overrides it later).
	if strings.TrimSpace(body.Text) != "" {
		st.sess.AutoTitle(body.Text)
	} else {
		st.sess.AutoTitle("Image")
	}
	emit := func(ev agent.Event) {
		ev.SessionID = sid
		st.mu.Lock()
		switch ev.Type {
		case "permission_request":
			p := ev
			st.pending = &p
		case "tool_result", "done", "error":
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
			st.sess.Touch()
			st.sess.Save(sessionDir())
			writeJSON(w, map[string]any{"ok": true})
			return
		}
		next := st.queue[0]
		st.queue = st.queue[1:]
		st.mu.Unlock()
		events.broadcast(agent.Event{Type: "user", SessionID: sid, Text: next.Text, Images: next.Images})
		err = st.agent.RunPrompt(ctx, st.sess, next, emit)
	}

	st.mu.Lock()
	st.running = false
	st.cancel = nil
	st.queue = nil
	st.pending = nil
	st.mu.Unlock()
	st.permit.cancelAll()
	st.sess.Touch()
	st.sess.Save(sessionDir())

	writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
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
	st.mu.Unlock()
	var p *agent.Event
	if pending != nil {
		cp := *pending
		p = &cp
	}
	writeJSON(w, map[string]any{"running": running, "pending": p, "queue": queue})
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
		st.queue = nil
	} else {
		for i, q := range st.queue {
			if q.Text == body.Text {
				st.queue = append(st.queue[:i], st.queue[i+1:]...)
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

// handleCompletion returns identifier-like words from the project for inline
// completion in the composer.
func (s *Server) handleCompletion(w http.ResponseWriter, r *http.Request) {
	st, _ := s.getState(r.URL.Query().Get("session_id"))
	if st == nil {
		writeJSON(w, map[string]any{"words": []string{}})
		return
	}
	root := st.agent.Root()
	s.mu.Lock()
	words, ok := s.words[root]
	s.mu.Unlock()
	if !ok {
		words = BuildWords(root, 4000)
		s.mu.Lock()
		s.words[root] = words
		s.mu.Unlock()
	}
	writeJSON(w, map[string]any{"words": words})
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
