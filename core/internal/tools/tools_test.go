package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/helios-live/blocks/core/internal/session"
)

func tmpRoot(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	// Resolve to handle macOS /var -> /private/var symlinks.
	r, err := filepath.EvalSymlinks(d)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestResolvePathEscape(t *testing.T) {
	root := tmpRoot(t)
	if _, err := ResolvePath(root, "../outside.txt"); err == nil {
		t.Fatal("expected escape to be rejected")
	}
	if _, err := ResolvePath(root, "/etc/passwd"); err == nil {
		t.Fatal("expected absolute outside path to be rejected")
	}
	if _, err := ResolvePath(root, "sub/file.txt"); err != nil {
		t.Fatalf("inside path rejected: %v", err)
	}
}

func TestPreviewEditDiff(t *testing.T) {
	root := tmpRoot(t)
	path := filepath.Join(root, "f.txt")
	if err := os.WriteFile(path, []byte("a\nb\nc\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	diff, err := PreviewEdit(path, EditArgs{Path: "f.txt", Old: "b", New: "B2"})
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	// Hunk header, context a, removed b, added B2, context c.
	want := []DiffLine{
		{Kind: "@", Text: "@@ -1,3 +1,3 @@"},
		{Kind: " ", Text: "a"},
		{Kind: "-", Text: "b"},
		{Kind: "+", Text: "B2"},
		{Kind: " ", Text: "c"},
	}
	if len(diff) != len(want) {
		t.Fatalf("diff = %+v", diff)
	}
	for i := range want {
		if diff[i] != want[i] {
			t.Fatalf("diff[%d] = %+v want %+v", i, diff[i], want[i])
		}
	}

	// Preview must not touch the file.
	if got := readAll(t, path); got != "a\nb\nc\n" {
		t.Fatalf("preview mutated file: %q", got)
	}

	// A missing file yields a before/after diff rather than an error, so the
	// approval card still shows what the edit proposes.
	missing, err := PreviewEdit(filepath.Join(root, "nope.txt"), EditArgs{Old: "x", New: "y"})
	if err != nil || len(missing) != 3 || missing[0].Kind != "@" || missing[1].Kind != "-" || missing[2].Kind != "+" {
		t.Fatalf("missing-file preview = %+v err=%v", missing, err)
	}
}

// TestPreviewEditPatchWindow proves the preview is a patch, not the whole file:
// a change near the middle must show only diffContext lines around it, and two
// distant changes must split into separate hunks.
func TestPreviewEditPatchWindow(t *testing.T) {
	root := tmpRoot(t)
	path := filepath.Join(root, "big.txt")

	var b strings.Builder
	for i := 1; i <= 40; i++ {
		fmt.Fprintf(&b, "line%02d\n", i)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	// Change line 20 only.
	diff, err := PreviewEdit(path, EditArgs{Path: "big.txt", Old: "line20", New: "LINE20"})
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if len(diff) != 1+(2*diffContext+1)+1 {
		t.Fatalf("expected a 1+%d+1-line hunk, got %d: %+v", 2*diffContext+1, len(diff), diff)
	}
	if diff[0].Kind != "@" || diff[0].Text != "@@ -17,7 +17,7 @@" {
		t.Fatalf("hunk header = %+v", diff[0])
	}
	var text []string
	for _, l := range diff {
		text = append(text, l.Text)
	}
	joined := strings.Join(text, "\n")
	if strings.Contains(joined, "line01") || strings.Contains(joined, "line40") {
		t.Fatalf("whole file leaked into patch:\n%s", joined)
	}
}

// TestPreviewEditTwoHunks proves distant changes split into separate hunks
// instead of one giant window spanning everything between them.
func TestPreviewEditTwoHunks(t *testing.T) {
	root := tmpRoot(t)
	path := filepath.Join(root, "dup.txt")

	var b strings.Builder
	for i := 1; i <= 40; i++ {
		if i == 5 || i == 35 {
			b.WriteString("marker\n")
		} else {
			fmt.Fprintf(&b, "line%02d\n", i)
		}
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	diff, err := PreviewEdit(path, EditArgs{Path: "dup.txt", Old: "marker", New: "MARKER", ReplaceAll: true})
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	var headers []string
	for _, l := range diff {
		if l.Kind == "@" {
			headers = append(headers, l.Text)
		}
	}
	if len(headers) != 2 {
		t.Fatalf("expected 2 hunks, got %d: %+v", len(headers), diff)
	}
	if headers[0] != "@@ -2,7 +2,7 @@" || headers[1] != "@@ -32,7 +32,7 @@" {
		t.Fatalf("hunk headers = %v", headers)
	}
}

func readAll(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestEditReturnsDiff checks that a successful edit reports only the changed
// hunk, not the whole file, so the UI can show a small patch.
func TestEditReturnsDiff(t *testing.T) {
	root := tmpRoot(t)
	ctx := context.Background()
	var b strings.Builder
	for i := 1; i <= 20; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	WriteTool{}.Run(ctx, root, json.RawMessage(`{"path":"f.txt","content":`+strconv.Quote(b.String())+`}`))
	e := EditTool{}.Run(ctx, root, json.RawMessage(`{"path":"f.txt","old_string":"line 10\n","new_string":"line ten\n"}`))
	if e.Error {
		t.Fatalf("edit: %s", e.Output)
	}
	var adds, dels, ctxLines int
	for _, l := range e.Diff {
		switch l.Kind {
		case "+":
			adds++
		case "-":
			dels++
		case " ":
			ctxLines++
		}
	}
	if adds != 1 || dels != 1 || ctxLines != 2*diffContext {
		t.Fatalf("diff = %+v; want 1 add, 1 del, %d context", e.Diff, 2*diffContext)
	}
	if e.Diff[0].Kind != "@" || e.Diff[0].Text != "@@ -7,7 +7,7 @@" {
		t.Fatalf("hunk header = %+v", e.Diff[0])
	}
	if bad := (EditTool{}).Run(ctx, root, json.RawMessage(`{"path":"f.txt","old_string":"nope","new_string":"x"}`)); !bad.Error || bad.Diff != nil {
		t.Fatalf("failed edit should carry no diff: %+v", bad)
	}
}

func TestReadWriteEditDelete(t *testing.T) {
	root := tmpRoot(t)
	ctx := context.Background()

	r := WriteTool{}.Run(ctx, root, json.RawMessage(`{"path":"a/b.txt","content":"hello world"}`))
	if r.Error {
		t.Fatalf("write: %s", r.Output)
	}

	rd := ReadTool{}.Run(ctx, root, json.RawMessage(`{"path":"a/b.txt"}`))
	if rd.Error || rd.Output != "1: hello world\n" {
		t.Fatalf("read: %q err=%v", rd.Output, rd.Error)
	}

	e := EditTool{}.Run(ctx, root, json.RawMessage(`{"path":"a/b.txt","old_string":"world","new_string":"there"}`))
	if e.Error {
		t.Fatalf("edit: %s", e.Output)
	}
	rd2 := ReadTool{}.Run(ctx, root, json.RawMessage(`{"path":"a/b.txt"}`))
	if rd2.Output != "1: hello there\n" {
		t.Fatalf("post-edit read: %q", rd2.Output)
	}

	// Ambiguous edit must fail without replace_all.
	WriteTool{}.Run(ctx, root, json.RawMessage(`{"path":"dup.txt","content":"x x"}`))
	amb := EditTool{}.Run(ctx, root, json.RawMessage(`{"path":"dup.txt","old_string":"x","new_string":"y"}`))
	if !amb.Error {
		t.Fatal("expected ambiguous edit to fail")
	}

	d := DeleteTool{}.Run(ctx, root, json.RawMessage(`{"path":"a/b.txt"}`))
	if d.Error {
		t.Fatalf("delete: %s", d.Output)
	}
	if _, err := os.Stat(filepath.Join(root, "a/b.txt")); !os.IsNotExist(err) {
		t.Fatal("file still exists after delete")
	}
}

func TestGlobAndGrep(t *testing.T) {
	root := tmpRoot(t)
	ctx := context.Background()
	WriteTool{}.Run(ctx, root, json.RawMessage(`{"path":"x/one.go","content":"package x\nfunc foo() {}\n"}`))
	WriteTool{}.Run(ctx, root, json.RawMessage(`{"path":"y/two.txt","content":"nothing here\n"}`))

	g := GlobTool{}.Run(ctx, root, json.RawMessage(`{"pattern":"**/*.go"}`))
	if g.Error || g.Output != "x/one.go\n" {
		t.Fatalf("glob: %q err=%v", g.Output, g.Error)
	}
	gr := GrepTool{}.Run(ctx, root, json.RawMessage(`{"pattern":"func foo","path":".","glob":"*","limit":10000}`))
	if gr.Error || gr.Output == "(no matches)" {
		t.Fatalf("grep: %q err=%v", gr.Output, gr.Error)
	}
}

func TestReadOutsideGrant(t *testing.T) {
	root := tmpRoot(t)
	outside := t.TempDir()
	outside, err := filepath.EvalSymlinks(outside)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(target, []byte("outside content\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	// Without the grant, reading outside the root is rejected by the sandbox.
	if r := (ReadTool{}).Run(ctx, root, json.RawMessage(`{"path":`+strconv.Quote(target)+`}`)); !r.Error {
		t.Fatalf("expected sandbox rejection, got %q", r.Output)
	}

	// With the grant, the same read succeeds.
	granted := WithReadOutside(ctx)
	r := ReadTool{}.Run(granted, root, json.RawMessage(`{"path":`+strconv.Quote(target)+`}`))
	if r.Error || r.Output != "1: outside content\n" {
		t.Fatalf("granted read: %q err=%v", r.Output, r.Error)
	}
	// And grep over an outside directory reaches it too.
	gr := GrepTool{}.Run(granted, root, json.RawMessage(`{"pattern":"outside","path":`+strconv.Quote(outside)+`,"glob":"*","limit":10000}`))
	if gr.Error || gr.Output == "(no matches)" {
		t.Fatalf("granted grep: %q err=%v", gr.Output, gr.Error)
	}
}

func TestBash(t *testing.T) {
	root := tmpRoot(t)
	ctx := context.Background()
	r := BashTool{}.Run(ctx, root, json.RawMessage(`{"command":"echo hi"}`))
	if r.Error || r.Output != "hi\n" {
		t.Fatalf("bash echo: %q err=%v", r.Output, r.Error)
	}
	bad := BashTool{}.Run(ctx, root, json.RawMessage(`{"command":"exit 3"}`))
	if !bad.Error {
		t.Fatalf("expected non-zero exit to be flagged: %q", bad.Output)
	}
}

func TestTodoTool(t *testing.T) {
	sess := session.New("/tmp/p")
	tool := NewTodoTool(sess)
	if tool.Name() != "todo" {
		t.Fatalf("name = %q", tool.Name())
	}

	r := tool.Run(context.Background(), "/tmp/p", json.RawMessage(`{"todos":[
		{"content":"Plan","status":"completed"},
		{"content":"Build","status":"in_progress","activeForm":"Building"},
		{"content":"Test","status":"pending"}
	]}`))
	if r.Error {
		t.Fatalf("run: %s", r.Output)
	}
	got := sess.TodosSnapshot()
	if len(got) != 3 || got[1].Status != session.TodoInProgress {
		t.Fatalf("unexpected todos: %+v", got)
	}

	// Invalid JSON is a tool error and must not touch the stored list.
	if bad := tool.Run(context.Background(), "/tmp/p", json.RawMessage(`{`)); !bad.Error {
		t.Fatal("expected error for malformed args")
	}
	if n := len(sess.TodosSnapshot()); n != 3 {
		t.Fatalf("list changed after bad input: %d", n)
	}

	// An empty list clears the plan.
	if clr := tool.Run(context.Background(), "/tmp/p", json.RawMessage(`{"todos":[]}`)); clr.Error {
		t.Fatalf("clear: %s", clr.Output)
	}
	if n := len(sess.TodosSnapshot()); n != 0 {
		t.Fatalf("expected cleared list, got %d", n)
	}
}

func TestTodoToolNoSession(t *testing.T) {
	tool := NewTodoTool(nil)
	if r := tool.Run(context.Background(), "", json.RawMessage(`{"todos":[]}`)); !r.Error {
		t.Fatal("expected error when tool has no session")
	}
}
