package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type BashTool struct{}

func (BashTool) Name() string { return "bash" }
func (BashTool) Description() string {
	return "Run a shell command with cwd set to the project root. Captures stdout and stderr."
}
func (BashTool) Schema() json.RawMessage {
	return mustSchema(`{
		"type":"object",
		"properties":{
			"command":{"type":"string","description":"Shell command to run."},
			"timeout_ms":{"type":"integer","description":"Timeout in milliseconds (default 120000). Does not apply to background jobs."},
			"run_in_background":{"type":"boolean","description":"Start the command as a background job and return at once (for servers, watchers, long builds). Check it with the job tool."}
		},
		"required":["command"]
	}`)
}

func (BashTool) Run(ctx context.Context, root string, args json.RawMessage) Result {
	var a struct {
		Command    string `json:"command"`
		TimeoutMs  int    `json:"timeout_ms"`
		Background bool   `json:"run_in_background"`
	}
	if err := decode(args, &a); err != nil {
		return Result{Output: err.Error(), Error: true}
	}
	if a.TimeoutMs <= 0 {
		a.TimeoutMs = 120000
	}
	jobs := JobsFrom(ctx)
	if a.Background && jobs == nil {
		return Result{Output: "run_in_background is not available here; run the command in the foreground", Error: true}
	}
	// The process gets its own context, detached from the call's cancellation
	// (but keeping its values, e.g. the access grant), so it can outlive this
	// call when moved to the background. While in the foreground, a stop or
	// timeout of the call is forwarded to it explicitly below.
	procCtx, procCancel := context.WithCancel(context.WithoutCancel(ctx))

	cwd := root
	if cwd == "" {
		cwd = "."
	}
	// Confine the shell to the project root at the OS level unless this call
	// holds the exec grant. The prefix (when present) wraps the shell so every
	// process it forks inherits the jail.
	name := "/bin/sh"
	argv := []string{"-c", a.Command}
	if prefix, ok := sandboxShell(ctx, root); ok {
		name = prefix[0]
		argv = append(append([]string{}, prefix[1:]...), "/bin/sh", "-c", a.Command)
	}
	cmd := exec.CommandContext(procCtx, name, argv...)
	cmd.Dir = cwd
	// Run the command in its own process group so that a stop (or timeout)
	// takes down the whole tree. /bin/sh forks children for pipelines,
	// `a; b`, backgrounded jobs, etc., and killing only the shell would leave
	// those grandchildren running as orphans.
	setupProcess(cmd)
	// Replace the default cancel (which kills only the shell) with one that
	// signals the entire group. Without this the shell may exit while a child
	// keeps running — and keeps the output pipe open, so Wait never returns.
	cmd.Cancel = func() error { return terminate(cmd) }
	// Bound the wait for the output pipe to drain after cancellation. If some
	// process still holds it open, Wait gives up and returns instead of
	// blocking the agent loop forever.
	cmd.WaitDelay = 3 * time.Second

	// The same writer for stdout and stderr keeps them interleaved in one pipe.
	// It also forwards each chunk to the live sink (when the caller set one)
	// so the UI can show output while the command is still running.
	w := &teeWriter{sink: outputFrom(ctx)}
	if a.Background {
		w.sink = nil // nothing in the UI is waiting on a background job's output
	}
	cmd.Stdout = w
	cmd.Stderr = w
	started := time.Now()
	if err := cmd.Start(); err != nil {
		procCancel()
		return Result{Output: err.Error(), Error: true}
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	if a.Background {
		job := jobs.adopt(a.Command, w, waitCh, procCancel, started)
		return Result{Output: fmt.Sprintf("Started background job %s. Check it with the job tool: {\"action\":\"output\",\"id\":%q} (add \"wait_ms\" to wait for it to finish), or stop it with {\"action\":\"kill\",\"id\":%q}.", job.ID, job.ID, job.ID)}
	}

	// Without a jobs registry there is nowhere to hand the process off to, so
	// an interjection is ignored and the command runs to completion.
	interject := InterjectFrom(ctx)
	if jobs == nil {
		interject = nil
	}
	timer := time.NewTimer(time.Duration(a.TimeoutMs) * time.Millisecond)
	defer timer.Stop()

	var err error
	cancelled, timedOut := false, false
	select {
	case err = <-waitCh:
	case <-ctx.Done():
		cancelled = true
		procCancel()
		err = <-waitCh
	case <-timer.C:
		timedOut = true
		procCancel()
		err = <-waitCh
	case <-interject:
		// The user wants their new message seen now. Leave the command
		// running as a background job and hand control back to the model.
		w.detach()
		job := jobs.adopt(a.Command, w, waitCh, procCancel, started)
		so := strings.TrimRight(clipTail(job.unread(), maxJobOutput), "\n")
		if so == "" {
			so = "(no output yet)"
		}
		return Result{Output: fmt.Sprintf(
			"[moved to background as job %s after %s: the user sent a new message while this command was running. It is still running.]\n"+
				"Output so far:\n%s\n\n"+
				"Read the user's new message first, then decide what to do with this job. Use the job tool: "+
				"{\"action\":\"output\",\"id\":%q} for new output and whether it finished (add \"wait_ms\" to wait), "+
				"{\"action\":\"kill\",\"id\":%q} to stop it.",
			job.ID, time.Since(started).Round(time.Second), so, job.ID, job.ID)}
	}
	procCancel()
	out := w.String()

	// A stop button / timeout cancels the call mid-flight. Report it distinctly
	// so the transcript reads "[cancelled]" rather than a confusing signal exit.
	if cancelled {
		return Result{Output: strings.TrimRight(out+"\n[cancelled]", "\n"), Error: true}
	}
	if timedOut {
		return Result{Output: strings.TrimRight(out+"\n[timed out after "+itoa(a.TimeoutMs)+"ms]", "\n"), Error: true}
	}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return Result{Output: appendStatus(out, ee.ExitCode()), Error: true}
		}
		return Result{Output: err.Error(), Error: true}
	}
	if out == "" {
		return Result{Output: "(no output)"}
	}
	return Result{Output: out}
}

// maxLiveOutput caps how much output is streamed live. Beyond it the UI waits
// for the final result, so a runaway command cannot flood the event stream.
const maxLiveOutput = 256 << 10

// teeWriter buffers a command's output and forwards it to a live sink.
type teeWriter struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	sink func(string)
	sent int
	// carry holds a trailing partial UTF-8 sequence: a pipe read can split a
	// multi-byte character, and sending half of it would show as garbage.
	carry []byte
	// bg and base are set once the command becomes a background job; see trim.
	bg   bool
	base int
}

func (t *teeWriter) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf.Write(p)
	t.trim()
	if t.sink == nil || t.sent >= maxLiveOutput {
		return len(p), nil
	}
	chunk := append(t.carry, p...)
	t.carry = nil
	if room := maxLiveOutput - t.sent; len(chunk) > room {
		chunk = chunk[:room]
	}
	// Hold back an incomplete rune at the end (at most 3 bytes).
	cut := len(chunk)
	for i := len(chunk) - 1; i >= 0 && i >= len(chunk)-3; i-- {
		if utf8.RuneStart(chunk[i]) {
			if !utf8.FullRune(chunk[i:]) {
				cut = i
			}
			break
		}
	}
	if cut < len(chunk) {
		t.carry = append([]byte(nil), chunk[cut:]...)
		chunk = chunk[:cut]
	}
	if len(chunk) > 0 {
		t.sent += len(chunk)
		t.sink(string(chunk))
	}
	return len(p), nil
}

func (t *teeWriter) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.buf.String()
}

// detach stops live streaming: once a command moves to the background its
// tool call is over, so further output is only read through the job tool.
func (t *teeWriter) detach() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sink = nil
	t.carry = nil
}

// maxJobBuffer bounds what a background job keeps in memory; a long-running
// server or watcher would otherwise grow its buffer forever.
const maxJobBuffer = 4 << 20

// background marks the writer as owned by a background job: from now on the
// oldest output is dropped past maxJobBuffer.
func (t *teeWriter) background() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.bg = true
	t.trim()
}

// trim drops the oldest output of a background job beyond the cap. Offsets
// stay absolute (base counts dropped bytes) so readers resume correctly.
func (t *teeWriter) trim() {
	if over := t.buf.Len() - maxJobBuffer; t.bg && over > 0 {
		t.buf.Next(over)
		t.base += over
	}
}

// since returns the output after absolute byte offset off, plus the new end.
func (t *teeWriter) since(off int) (string, int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	end := t.base + t.buf.Len()
	if off < t.base {
		off = t.base
	}
	if off > end {
		off = end
	}
	return string(t.buf.Bytes()[off-t.base:]), end
}

func appendStatus(out string, code int) string {
	out = strings.TrimRight(out, "\n")
	if out == "" {
		return "[exit " + itoa(code) + "]"
	}
	return out + "\n[exit " + itoa(code) + "]"
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
