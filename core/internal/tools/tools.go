// Package tools implements the agent's file and shell tools, sandboxed to a
// project root.
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type Result struct {
	Output string
	Error  bool
	// Diff is the line diff a successful edit applied, so the UI can show
	// what changed instead of the whole file. Nil for other tools.
	Diff []DiffLine
	// Duration is how long the tool itself ran (set by the agent, not the
	// tool). Zero when the call never ran, e.g. it was denied.
	Duration time.Duration
}

type Tool interface {
	Name() string
	Description() string
	Schema() json.RawMessage
	Run(ctx context.Context, root string, args json.RawMessage) Result
}

// Registry holds the available tools.
type Registry struct {
	tools map[string]Tool
	order []string
}

func NewRegistry() *Registry {
	r := &Registry{tools: map[string]Tool{}}
	for _, t := range []Tool{
		ReadTool{}, GlobTool{}, GrepTool{}, WriteTool{}, EditTool{}, DeleteTool{}, BashTool{}, AskTool{},
	} {
		r.Add(t)
	}
	return r
}

func (r *Registry) Add(t Tool) {
	if _, ok := r.tools[t.Name()]; !ok {
		r.order = append(r.order, t.Name())
	}
	r.tools[t.Name()] = t
}

func (r *Registry) Get(name string) (Tool, bool) {
	t, ok := r.tools[name]
	return t, ok
}

func (r *Registry) All() []Tool {
	out := make([]Tool, 0, len(r.order))
	for _, n := range r.order {
		out = append(out, r.tools[n])
	}
	return out
}

// ResolvePath resolves p relative to root and guarantees the result stays
// inside root after symlink resolution. It returns the absolute clean path.
func ResolvePath(root, p string) (string, error) {
	if root == "" {
		abs, err := filepath.Abs(p)
		if err != nil {
			return "", err
		}
		return abs, nil
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	// Canonicalize the root so that symlinked roots (e.g. /tmp on macOS,
	// which resolves to /private/tmp) compare correctly.
	realRoot, err := resolveExisting(absRoot)
	if err != nil {
		return "", err
	}
	var target string
	if filepath.IsAbs(p) {
		target = filepath.Clean(p)
	} else {
		target = filepath.Join(absRoot, p)
	}
	target = filepath.Clean(target)

	// Resolve symlinks on the deepest existing ancestor to catch escapes.
	resolved, err := resolveExisting(target)
	if err != nil {
		return "", err
	}
	if !Within(realRoot, resolved) {
		return "", fmt.Errorf("path %q resolves outside project root %q", p, absRoot)
	}
	return target, nil
}

func Within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != "..")
}

// Access is the set of filesystem privileges granted for a single tool call.
// Tools resolve paths against the project root unless the matching bit is set,
// which happens only after the governor has obtained user approval for this
// exact call (or a session-wide capability covering it).
type Access uint8

const (
	// AccessRead permits read-only tools (read/glob/grep) to reach outside root.
	AccessRead Access = 1 << iota
	// AccessWrite permits mutating tools (write/edit/delete) to reach outside
	// root. It is never implied by AccessRead: reading /etc/passwd must not
	// silently upgrade into overwriting it.
	AccessWrite
	// AccessExec lifts the OS-level shell jail for one command. Without it the
	// bash tool runs confined to the project root, so an approved command that
	// genuinely needs to touch the wider machine runs unsandboxed.
	AccessExec
)

// Has reports whether every bit in want is present in a.
func (a Access) Has(want Access) bool { return a&want == want }

// accessKey carries the per-call Access grant.
type accessKey struct{}

// WithAccess returns a context carrying the given filesystem grant.
func WithAccess(ctx context.Context, a Access) context.Context {
	return context.WithValue(ctx, accessKey{}, a)
}

// AccessFrom reports the grant carried by ctx (zero when unrestricted-inside).
func AccessFrom(ctx context.Context) Access {
	a, _ := ctx.Value(accessKey{}).(Access)
	return a
}

// outputKey carries a per-call live output sink.
type outputKey struct{}

// WithOutput returns a context whose tool run streams its output, chunk by
// chunk, to sink while it runs (bash only). The final Result still carries
// the full output; the sink is purely for live display.
func WithOutput(ctx context.Context, sink func(string)) context.Context {
	return context.WithValue(ctx, outputKey{}, sink)
}

// outputFrom reports the live output sink carried by ctx, or nil.
func outputFrom(ctx context.Context) func(string) {
	f, _ := ctx.Value(outputKey{}).(func(string))
	return f
}

// WithReadOutside is the read-only shorthand, kept for readability at call
// sites and for the tools that only ever read.
func WithReadOutside(ctx context.Context) context.Context {
	return WithAccess(ctx, AccessFrom(ctx)|AccessRead)
}

// ReadOutsideAllowed reports whether the context carries a read grant.
func ReadOutsideAllowed(ctx context.Context) bool {
	return AccessFrom(ctx).Has(AccessRead)
}

// WriteOutsideAllowed reports whether the context carries a write grant.
func WriteOutsideAllowed(ctx context.Context) bool {
	return AccessFrom(ctx).Has(AccessWrite)
}

// resolveReadPath resolves a read path, honoring a read grant.
func resolveReadPath(ctx context.Context, root, p string) (string, error) {
	if ReadOutsideAllowed(ctx) {
		return ResolvePathLoose(root, p)
	}
	return ResolvePath(root, p)
}

// resolveWritePath resolves a mutating path, honoring a write grant. A write
// grant also covers reads of the same path, since an edit must read the file
// it rewrites.
func resolveWritePath(ctx context.Context, root, p string) (string, error) {
	if WriteOutsideAllowed(ctx) {
		return ResolvePathLoose(root, p)
	}
	return ResolvePath(root, p)
}

// ResolvePathLoose resolves p relative to root without requiring the result to
// stay inside root. Only callers holding the matching grant should use it.
func ResolvePathLoose(root, p string) (string, error) {
	if root == "" || filepath.IsAbs(p) {
		return filepath.Abs(p)
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	return filepath.Clean(filepath.Join(absRoot, p)), nil
}

func resolveExisting(p string) (string, error) {
	cur := p
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			return resolved, nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p, nil
		}
		cur = parent
	}
}

func decode(args json.RawMessage, v any) error {
	if len(args) == 0 {
		return nil
	}
	return json.Unmarshal(args, v)
}

func mustSchema(s string) json.RawMessage { return json.RawMessage(s) }
