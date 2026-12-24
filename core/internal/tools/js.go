package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// JSTool is loc's persistent V8 context (github.com/helios-live/loc,
// `loc -engine`) as a tool: the "loc" provider's only tool. Each session gets
// its own long-lived loc process, so variables survive between calls and
// turns and one session's long script never holds up another's; it dies with
// the session or blocks (its stdin closes). fs.* inside it is
// confined to the root by loc itself; fetch, git and store reach further,
// which is what the governor's judge weighs.
//
// Marks adds the message_ids parameter (session.MarkRefs); the agent reads
// it from the call, the engine never sees it.
type JSTool struct{ Marks bool }

// LocBin finds the loc binary: $BLOCKS_LOC_BIN, PATH, then the usual
// install spots (an app opened from Finder has a bare PATH).
func LocBin() string {
	if p := os.Getenv("BLOCKS_LOC_BIN"); p != "" {
		return p
	}
	if p, err := exec.LookPath("loc"); err == nil {
		return p
	}
	home, _ := os.UserHomeDir()
	for _, p := range []string{
		filepath.Join(home, ".local", "bin", "loc"),
		"/opt/homebrew/bin/loc",
		"/usr/local/bin/loc",
	} {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	return "loc"
}

// LocPrompt is the system prompt loc gives a model driving its js tool
// (tool rules plus what loc has learned for this project).
func LocPrompt(root string) (string, error) {
	out, err := exec.Command(LocBin(), "-prompt", "-root", root).Output()
	if err != nil {
		return "", fmt.Errorf("loc -prompt: %w", err)
	}
	return string(out), nil
}

func (JSTool) Name() string { return "js" }

func (JSTool) Description() string {
	return "Run a JavaScript script in the persistent V8 context. Returns LOG, RESULT or ERROR."
}

func (t JSTool) Schema() json.RawMessage {
	if t.Marks {
		return json.RawMessage(`{"type":"object","properties":{"code":{"type":"string","description":"JavaScript source"},"message_ids":{"type":"array","items":{"type":"integer"},"description":"Earlier results you no longer need, by the N in the [message_id: N] at their end. They are removed from your context later, when that is cheap; originals can be recalled. Mark every result as soon as it is used up."}},"required":["code"]}`)
	}
	return json.RawMessage(`{"type":"object","properties":{"code":{"type":"string","description":"JavaScript source"}},"required":["code"]}`)
}

// FinishedPrefix starts the output of a call whose script called
// finish(answer). The prefix is followed by the answer's byte length and a
// newline, then the answer, a blank line and the engine feedback. The length
// matters: answers often hold blank lines (paragraphs, fenced blocks), so the
// feedback can't be found by searching for one.
const FinishedPrefix = "FINISHED "

func finishedOutput(answer, feedback string) string {
	return FinishedPrefix + strconv.Itoa(len(answer)) + "\n" + answer + "\n\n" + feedback
}

// SplitFinished returns the answer from a finished call's output, and false
// for any other output.
func SplitFinished(out string) (string, bool) {
	rest, ok := strings.CutPrefix(out, FinishedPrefix)
	if !ok {
		return "", false
	}
	head, body, _ := strings.Cut(rest, "\n")
	n, err := strconv.Atoi(head)
	if err != nil || n < 0 || n > len(body) {
		return body, true
	}
	return body[:n], true
}

func (JSTool) Run(ctx context.Context, root string, args json.RawMessage) Result {
	var a struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(args, &a); err != nil || strings.TrimSpace(a.Code) == "" {
		return Result{Output: "js: missing code", Error: true}
	}
	key := engineKey(root, jsSessionFrom(ctx))
	e, err := acquireEngine(ctx, key, root)
	if err != nil {
		return Result{Output: "js: not run: " + err.Error(), Error: true}
	}
	defer e.release()
	resp, err := e.run(ctx, a.Code)
	if err != nil {
		dropEngine(key, e)
		return Result{Output: "js: " + err.Error() + " (the JS context was lost; a new one starts on the next call)", Error: true}
	}
	if resp.Finished {
		return Result{Output: finishedOutput(resp.Answer, resp.Feedback)}
	}
	return Result{Output: resp.Feedback, Error: resp.Error}
}

type engineResp struct {
	Feedback string `json:"feedback"`
	Error    bool   `json:"error"`
	Finished bool   `json:"finished"`
	Answer   string `json:"answer"`
	Started  []int  `json:"started"` // background jobs the script started
}

type locEngine struct {
	session string        // whose context this is ("" outside a session)
	turn    chan struct{} // holds one token: one script at a time per context
	cmd     *exec.Cmd
	in      io.WriteCloser
	lines   chan lineOrErr // everything loc writes except events
	gone    chan struct{}  // closed by stop
	once    sync.Once

	wmu    sync.Mutex
	cur    *JobHost         // the running call's host: jobs started now are its
	owners map[int]*JobHost // background job id -> the call that started it
	starts map[int]int64    // job id -> start time (unix ms)
}

type lineOrErr struct {
	l   engineLine
	err error
}

// JobHost is how the js tool reports the background jobs a call starts
// back to the session that made the call.
type JobHost struct {
	CallID string                    // the js call that started the job
	Wake   func(id int, text string) // a job ended unseen: message the session
	Update func(LocJob)              // a job started or ended (for the UI)
}

// LocJob is a background job of the js tool, as the UI shows it.
type LocJob struct {
	ID      int     `json:"id"`
	Cmd     string  `json:"cmd"`
	State   string  `json:"state"` // running | exited | killed
	Code    int     `json:"code"`
	Seconds float64 `json:"seconds"`
	Started int64   `json:"started"` // unix ms, for a live clock
	CallID  string  `json:"call_id"`
	ByUser  bool    `json:"by_user,omitempty"` // stopped from the UI
	Pid     int     `json:"-"`
	Log     string  `json:"-"`
}

type jsSessionKey struct{}

// WithJSSession names the session a js call belongs to; each session has its
// own JS context.
func WithJSSession(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, jsSessionKey{}, id)
}

func jsSessionFrom(ctx context.Context) string {
	id, _ := ctx.Value(jsSessionKey{}).(string)
	return id
}

type jobHostKey struct{}

// WithJobHost gives the js tool a way to report jobs to the calling session.
func WithJobHost(ctx context.Context, h *JobHost) context.Context {
	return context.WithValue(ctx, jobHostKey{}, h)
}

func jobHostFrom(ctx context.Context) *JobHost {
	h, _ := ctx.Value(jobHostKey{}).(*JobHost)
	return h
}

// read is the only reader of loc's stdout: events go to the session that
// started the job, everything else to the running script's run.
func (e *locEngine) read(sc *bufio.Scanner) {
	defer close(e.lines)
	for sc.Scan() {
		var l engineLine
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			e.put(lineOrErr{err: err})
			return
		}
		if l.Event != nil {
			e.event(l.Event)
			continue
		}
		if !e.put(lineOrErr{l: l}) {
			return
		}
	}
	err := sc.Err()
	if err == nil {
		err = io.EOF
	}
	e.put(lineOrErr{err: err})
}

// put hands a line to the running script, or gives up once loc is stopped.
func (e *locEngine) put(x lineOrErr) bool {
	select {
	case e.lines <- x:
		return true
	case <-e.gone:
		return false
	}
}

// event handles loc's job events: "job_state" on every start and end (for
// the UI), "job" when one ended and no script saw it (wake the session).
func (e *locEngine) event(ev *jobEvent) {
	e.wmu.Lock()
	h := e.owners[ev.ID]
	if h == nil && ev.Type == "job_state" && ev.State == "running" && e.cur != nil {
		h = e.cur
		e.owners[ev.ID] = h
		e.starts[ev.ID] = time.Now().Add(-time.Duration(ev.Seconds * float64(time.Second))).UnixMilli()
	}
	started := e.starts[ev.ID]
	e.wmu.Unlock()
	if h == nil {
		return
	}
	switch ev.Type {
	case "job_state":
		if h.Update != nil {
			h.Update(LocJob{ID: ev.ID, Cmd: ev.Cmd, State: ev.State, Code: ev.Code, Seconds: ev.Seconds,
				Started: started, CallID: h.CallID, Pid: ev.Pid, Log: ev.Log})
		}
	case "job":
		if h.Wake != nil {
			h.Wake(ev.ID, ev.note())
		}
	}
}

// jobEvent is loc's {"event":{"type":"job"|"job_state",...}}.
type jobEvent struct {
	Type    string  `json:"type"`
	ID      int     `json:"id"`
	Cmd     string  `json:"cmd"`
	State   string  `json:"state"` // exited | killed
	Code    int     `json:"code"`
	Seconds float64 `json:"seconds"`
	Tail    string  `json:"tail"`
	Pid     int     `json:"pid"`
	Log     string  `json:"log"`
}

// note is the message the session is woken with.
func (j *jobEvent) note() string {
	how := fmt.Sprintf("exited with code %d", j.Code)
	if j.State == "killed" {
		how = "was killed"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[background job %d %s after %.1fs: %s]\n", j.ID, how, j.Seconds, clipLine(j.Cmd))
	if clipLine(j.Cmd) != j.Cmd { // the UI's job card shows it whole; JSON keeps it on one line
		b.WriteString("Full command: ")
		enc := json.NewEncoder(&b) // ends with a newline
		enc.SetEscapeHTML(false)
		_ = enc.Encode(j.Cmd)
	}
	if t := strings.TrimRight(j.Tail, "\n"); t != "" {
		b.WriteString("End of its output:\n" + t + "\n")
	}
	if len(j.Tail) >= 2000 { // loc sends at most the last 2000 bytes
		fmt.Fprintf(&b, "(jobs.output(%d, {all: true}) has more.)", j.ID)
	}
	return strings.TrimRight(b.String(), "\n")
}

var (
	enginesMu sync.Mutex
	engines   = map[string]*locEngine{} // by engineKey
	jsOpen    = map[string]string{}     // sessions that may have a context -> parent session ("" if none)
)

// OpenJS lets a session have a JS context, until CloseJS. Only sessions on
// the tab bar are open.
func OpenJS(session string) {
	enginesMu.Lock()
	jsOpen[session] = ""
	enginesMu.Unlock()
}

// OpenSubagentJS does the same for a subagent's session; it closes with its
// parent, and stays closed if the parent already is.
func OpenSubagentJS(parent, session string) {
	enginesMu.Lock()
	if _, ok := jsOpen[parent]; ok {
		jsOpen[session] = parent
	}
	enginesMu.Unlock()
}

// engineKey is the root alone for calls outside a session.
func engineKey(root, session string) string {
	if session == "" {
		return root
	}
	return root + "\x00" + session
}

// acquireEngine returns the context for key once no other script runs in it;
// the caller releases it. Cancelling the wait leaves the running script alone.
func acquireEngine(ctx context.Context, key, root string) (*locEngine, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		e, err := engineFor(key, root, jsSessionFrom(ctx))
		if err != nil {
			return nil, err
		}
		select {
		case e.turn <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		select {
		case <-e.gone: // the script before this one lost the context
			e.release()
			continue
		default:
		}
		if err := ctx.Err(); err != nil {
			e.release()
			return nil, err
		}
		return e, nil
	}
}

func (e *locEngine) release() { <-e.turn }

// CloseJS ends the JS contexts of a session and its subagents, with the
// background jobs in them; no new one starts until OpenJS.
func CloseJS(session string) {
	if session == "" {
		return
	}
	enginesMu.Lock()
	gone := map[string]bool{session: true}
	for id, parent := range jsOpen {
		if parent == session {
			gone[id] = true
		}
	}
	for id := range gone {
		delete(jsOpen, id)
	}
	var es []*locEngine
	for k, e := range engines {
		if gone[e.session] {
			delete(engines, k)
			es = append(es, e)
		}
	}
	enginesMu.Unlock()
	for _, e := range es {
		e.in.Close()
		e.stop()
	}
}

func engineFor(key, root, session string) (*locEngine, error) {
	enginesMu.Lock()
	defer enginesMu.Unlock()
	if _, ok := jsOpen[session]; session != "" && !ok {
		return nil, errors.New("the session is closed")
	}
	if e := engines[key]; e != nil {
		return e, nil
	}
	store := filepath.Join(root, ".dream", "store.json")
	cmd := exec.Command(LocBin(), "-engine", "-approve", "-root", root, "-store", store)
	cmd.Dir = root
	cmd.Stderr = io.Discard
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start loc (%s): %w", LocBin(), err)
	}
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	e := &locEngine{
		session: session, turn: make(chan struct{}, 1), cmd: cmd, in: in,
		lines: make(chan lineOrErr), gone: make(chan struct{}),
		owners: map[int]*JobHost{}, starts: map[int]int64{},
	}
	go e.read(sc)
	engines[key] = e
	return e, nil
}

func dropEngine(key string, e *locEngine) {
	enginesMu.Lock()
	if engines[key] == e {
		delete(engines, key)
	}
	enginesMu.Unlock()
	e.in.Close()
	e.stop()
}

// stop ends loc: TERM first, so it can stop its background jobs, then KILL.
func (e *locEngine) stop() { e.once.Do(e.kill) }

func (e *locEngine) kill() {
	close(e.gone)
	done := make(chan struct{})
	go func() { e.cmd.Wait(); close(done) }()
	if e.cmd.Process.Signal(syscall.SIGTERM) != nil {
		e.cmd.Process.Kill()
		return
	}
	go func() {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			e.cmd.Process.Kill()
		}
	}()
}

// run sends one script and waits for its answer. A cancelled turn kills the
// context (a script can't be stopped half way otherwise). The caller holds
// the engine (acquireEngine).
func (e *locEngine) run(ctx context.Context, code string) (engineResp, error) {
	e.wmu.Lock()
	e.cur = jobHostFrom(ctx)
	e.wmu.Unlock()
	defer func() {
		e.wmu.Lock()
		e.cur = nil
		e.wmu.Unlock()
	}()
	b, _ := json.Marshal(map[string]string{"code": code})
	if _, err := e.in.Write(append(b, '\n')); err != nil {
		return engineResp{}, err
	}
	type res struct {
		r   engineResp
		err error
	}
	ch := make(chan res, 1)
	go func() {
		// Mid-script, fs.request() and ask() may send {"request":...} lines;
		// each is answered with one {"grant":...} or {"answer":...} line
		// before the script goes on.
		for {
			x, ok := <-e.lines
			if !ok {
				ch <- res{err: io.EOF}
				return
			}
			if x.err != nil {
				ch <- res{err: x.err}
				return
			}
			l := x.l
			if l.Request == nil {
				ch <- res{r: l.engineResp}
				return
			}
			var reply any
			if l.Request.Type == "ask" {
				reply = map[string]any{"answer": askEngine(ctx, l.Request)}
			} else {
				reply = map[string]string{"grant": askGrant(ctx, l.Request.Path, l.Request.Why)}
			}
			b, _ := json.Marshal(reply)
			if _, err := e.in.Write(append(b, '\n')); err != nil {
				ch <- res{err: err}
				return
			}
		}
	}()
	select {
	case x := <-ch:
		return x.r, x.err
	case <-ctx.Done():
		e.stop()
		return engineResp{}, ctx.Err()
	}
}

// engineLine is any line loc writes: a script's answer, or a request (a
// path grant from fs.request, or a question from ask()).
type engineLine struct {
	engineResp
	Request *engineRequest `json:"request"`
	Event   *jobEvent      `json:"event"`
}

type engineRequest struct {
	Type string `json:"type"` // "path" | "ask"
	// type "path"
	Path string `json:"path"`
	Why  string `json:"why"`
	// type "ask"
	Question string      `json:"question"`
	Header   string      `json:"header"`
	Options  []AskOption `json:"options"`
	Multi    bool        `json:"multi"`
}

// askEngine shows a script's ask() on the question card and returns the
// reply for loc. With no options it is a free-text question (the card's
// text row alone). Nobody to ask, or a skip, comes back as dismissed.
func askEngine(ctx context.Context, r *engineRequest) Answer {
	ask := askerFrom(ctx)
	q := Question{Question: strings.TrimSpace(r.Question), Header: r.Header, Options: r.Options, MultiSelect: r.Multi && len(r.Options) > 0}
	if ask == nil || q.Question == "" {
		return Answer{Dismissed: true}
	}
	ans, err := ask(ctx, []Question{q})
	if err != nil || len(ans) == 0 {
		return Answer{Dismissed: true}
	}
	return ans[0]
}

// Labels of the folder-access question; askGrant maps them to loc's grants.
const (
	grantAlways = "Always for this project"
	grantOnce   = "Until blocks restarts"
	grantDeny   = "Deny"
)

// askGrant asks the user whether the agent may use a folder outside the
// project root (loc's fs.request). "always" is saved by loc in the project's
// .dream/grants.json; "once" lasts as long as this loc process.
//
// A call already allowed to read and write outside the project (YOLO, or a
// session write grant) gets the folder without asking, until blocks restarts.
func askGrant(ctx context.Context, path, why string) string {
	if AccessFrom(ctx).Has(AccessRead | AccessWrite) {
		return "once"
	}
	ask := askerFrom(ctx)
	if ask == nil {
		return "deny"
	}
	q := "Allow the agent to read and write " + path + "?"
	if why != "" {
		q = "The agent says: " + why + ". " + q
	}
	ans, err := ask(ctx, []Question{{
		Header:   "Folder access",
		Question: q,
		Options: []AskOption{
			{Label: grantAlways, Description: "Saved for this project"},
			{Label: grantOnce, Description: "Not saved"},
			{Label: grantDeny},
		},
	}})
	if err != nil || len(ans) == 0 || ans[0].Dismissed || len(ans[0].Choices) == 0 {
		return "deny"
	}
	switch c := ans[0].Choices[0]; {
	case strings.HasPrefix(c, "Always"):
		return "always"
	case strings.HasPrefix(c, "Until"):
		return "once"
	}
	return "deny"
}
