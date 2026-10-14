package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"
)

// Jobs holds a session's background shell commands: ones the model started
// with run_in_background, and foreground ones that were moved to the
// background because the user sent a new message while they were running.
type Jobs struct {
	mu   sync.Mutex
	next int
	jobs map[string]*Job
}

func NewJobs() *Jobs { return &Jobs{jobs: map[string]*Job{}} }

// Job is one background command. Output keeps accumulating after the tool call
// that started it has returned; the job tool reads it incrementally.
type Job struct {
	ID      string
	Command string
	Started time.Time

	out    *teeWriter
	cancel context.CancelFunc
	done   chan struct{}

	mu       sync.Mutex
	read     int // bytes of output already returned to the model
	status   string
	finished time.Time
	killed   bool
}

// adopt takes ownership of a started command. wait delivers cmd.Wait's error.
func (j *Jobs) adopt(command string, out *teeWriter, wait <-chan error, cancel context.CancelFunc, started time.Time) *Job {
	out.background()
	j.mu.Lock()
	j.next++
	job := &Job{
		ID: fmt.Sprintf("bg%d", j.next), Command: command, Started: started,
		out: out, cancel: cancel, done: make(chan struct{}),
	}
	j.jobs[job.ID] = job
	j.mu.Unlock()
	go func() {
		err := <-wait
		job.mu.Lock()
		job.finished = time.Now()
		var ee *exec.ExitError
		switch {
		case job.killed:
			job.status = "killed"
		case err == nil:
			job.status = "exit 0"
		case errors.As(err, &ee):
			job.status = "exit " + itoa(ee.ExitCode())
		default:
			job.status = err.Error()
		}
		job.mu.Unlock()
		cancel()
		close(job.done)
	}()
	return job
}

func (j *Jobs) get(id string) *Job {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.jobs[strings.TrimSpace(id)]
}

func (j *Jobs) list() []*Job {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := make([]*Job, 0, len(j.jobs))
	for _, job := range j.jobs {
		out = append(out, job)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Started.Before(out[b].Started) })
	return out
}

// KillAll stops every running job. Called when the session is closed.
func (j *Jobs) KillAll() {
	if j == nil {
		return
	}
	for _, job := range j.list() {
		job.kill()
	}
}

func (job *Job) running() bool {
	select {
	case <-job.done:
		return false
	default:
		return true
	}
}

func (job *Job) kill() {
	if !job.running() {
		return
	}
	job.mu.Lock()
	job.killed = true
	job.mu.Unlock()
	job.cancel()
}

// state renders a one-line status, e.g. "bg1 running for 1m3s: npm test".
func (job *Job) state() string {
	job.mu.Lock()
	defer job.mu.Unlock()
	if job.status == "" {
		return fmt.Sprintf("%s running for %s: %s", job.ID, time.Since(job.Started).Round(time.Second), clipLine(job.Command))
	}
	return fmt.Sprintf("%s finished (%s) after %s: %s", job.ID, job.status, job.finished.Sub(job.Started).Round(time.Second), clipLine(job.Command))
}

// unread returns the output produced since the previous call.
func (job *Job) unread() string {
	job.mu.Lock()
	defer job.mu.Unlock()
	s, end := job.out.since(job.read)
	job.read = end
	return s
}

func clipLine(s string) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " ")
	if len(s) > 120 {
		return s[:120] + "…"
	}
	return s
}

// clipTail keeps the last n bytes of long output.
func clipTail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return fmt.Sprintf("[… %d earlier bytes omitted …]\n", len(s)-n) + s[len(s)-n:]
}

// ---- context plumbing ----

type jobsKey struct{}
type interjectKey struct{}

// WithJobs lets bash hand commands off to the session's background jobs.
func WithJobs(ctx context.Context, j *Jobs) context.Context {
	return context.WithValue(ctx, jobsKey{}, j)
}

// JobsFrom returns the session's jobs, or nil when backgrounding is unavailable.
func JobsFrom(ctx context.Context) *Jobs {
	j, _ := ctx.Value(jobsKey{}).(*Jobs)
	return j
}

// WithInterject carries a channel that closes when the user asks for their
// queued message to be delivered now. Long-running tools return early on it.
func WithInterject(ctx context.Context, ch <-chan struct{}) context.Context {
	return context.WithValue(ctx, interjectKey{}, ch)
}

// InterjectFrom returns the interject channel (nil, which never fires, if none).
func InterjectFrom(ctx context.Context) <-chan struct{} {
	ch, _ := ctx.Value(interjectKey{}).(<-chan struct{})
	return ch
}

// ---- job tool ----

const maxJobOutput = 30000

// JobTool lets the model inspect and stop its background commands.
type JobTool struct{ Jobs *Jobs }

func NewJobTool(j *Jobs) *JobTool { return &JobTool{Jobs: j} }

func (*JobTool) Name() string { return "job" }
func (*JobTool) Description() string {
	return "Inspect or stop background shell jobs (started by bash with run_in_background, or moved to the background when the user interjected). " +
		"'output' returns the job's status and any output produced since the last check; set wait_ms to wait for it to finish first. " +
		"'kill' stops the job. 'list' shows all jobs."
}
func (*JobTool) Schema() json.RawMessage {
	return mustSchema(`{
		"type":"object",
		"properties":{
			"action":{"type":"string","enum":["output","kill","list"]},
			"id":{"type":"string","description":"Job id, e.g. bg1. Required for output and kill."},
			"wait_ms":{"type":"integer","description":"For output: wait up to this long for the job to finish (max 120000)."}
		},
		"required":["action"]
	}`)
}

func (t *JobTool) Run(ctx context.Context, root string, args json.RawMessage) Result {
	var a struct {
		Action string `json:"action"`
		ID     string `json:"id"`
		WaitMs int    `json:"wait_ms"`
	}
	if err := decode(args, &a); err != nil {
		return Result{Output: err.Error(), Error: true}
	}
	if t.Jobs == nil {
		return Result{Output: "background jobs are not available here", Error: true}
	}
	if a.Action == "list" {
		jobs := t.Jobs.list()
		if len(jobs) == 0 {
			return Result{Output: "no background jobs"}
		}
		lines := make([]string, len(jobs))
		for i, j := range jobs {
			lines[i] = j.state()
		}
		return Result{Output: strings.Join(lines, "\n")}
	}
	job := t.Jobs.get(a.ID)
	if job == nil {
		return Result{Output: "no such job " + a.ID + " (use action list)", Error: true}
	}
	switch a.Action {
	case "output":
		if a.WaitMs > 0 && job.running() {
			if a.WaitMs > 120000 {
				a.WaitMs = 120000
			}
			timer := time.NewTimer(time.Duration(a.WaitMs) * time.Millisecond)
			select {
			case <-job.done:
			case <-timer.C:
			case <-ctx.Done():
			case <-InterjectFrom(ctx):
			}
			timer.Stop()
		}
		out := clipTail(job.unread(), maxJobOutput)
		if out == "" {
			out = "(no new output)"
		}
		return Result{Output: "[" + job.state() + "]\n" + strings.TrimRight(out, "\n")}
	case "kill":
		if !job.running() {
			return Result{Output: "[" + job.state() + "]"}
		}
		job.kill()
		select {
		case <-job.done:
		case <-time.After(5 * time.Second):
		}
		return Result{Output: "[" + job.state() + "]"}
	}
	return Result{Output: "unknown action " + a.Action, Error: true}
}
