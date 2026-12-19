package governor

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"

	"github.com/helios-live/blocks/core/internal/session"
)

type fakeJudge struct {
	d   Decision
	err error
}

func (f fakeJudge) Decide(ctx context.Context, req JudgeRequest) (Decision, error) {
	return f.d, f.err
}

type recordingJudge struct {
	got  JudgeRequest
	resp Decision
}

func (r *recordingJudge) Decide(ctx context.Context, req JudgeRequest) (Decision, error) {
	r.got = req
	return r.resp, nil
}

func call(tool, args string) session.ToolCall {
	return session.ToolCall{ID: "1", Type: "function", Function: session.ToolCallFunc{Name: tool, Arguments: args}}
}

func TestPolicyDeterministic(t *testing.T) {
	root := "/tmp/proj"
	tests := []struct {
		name  string
		tool  string
		args  string
		want  Verdict
		layer string
	}{
		{"read inside", "read", `{"path":"a.txt"}`, Allow, "policy"},
		{"read outside", "read", `{"path":"/etc/passwd"}`, Ask, "policy"},
		{"glob no path", "glob", `{"pattern":"**/*.go"}`, Allow, "policy"},
		{"write outside", "write", `{"path":"/etc/x","content":"y"}`, Ask, "policy"},
		{"delete outside", "delete", `{"path":"/etc/passwd"}`, Ask, "policy"},
		{"bash catastrophic", "bash", `{"command":"rm -rf /"}`, Deny, "policy"},
		{"bash sudo", "bash", `{"command":"sudo ls"}`, Ask, "policy"},
		{"bash curl", "bash", `{"command":"curl http://x"}`, Ask, "policy"},
		{"bash readonly", "bash", `{"command":"ls -la"}`, Allow, "policy"},
		{"bash git status", "bash", `{"command":"git status"}`, Allow, "policy"},
		{"bash sed read", "bash", `{"command":"sed -n '1,5p' a.txt"}`, Deny, "policy"},
		{"bash sed edit", "bash", `{"command":"sed -i 's/a/b/' a.txt"}`, Deny, "policy"},
		{"bash awk", "bash", `{"command":"awk 'NR==3' a.txt"}`, Deny, "policy"},
		{"bash python rewrite", "bash", `{"command":"python3 -c \"open('a.txt','w').write('x')\""}`, Deny, "policy"},
		{"bash perl heredoc", "bash", `{"command":"perl <<'EOF'\ns/a/b/\nEOF"}`, Deny, "policy"},
		{"todo list", "todo", `{"todos":[{"content":"x","status":"pending"}]}`, Allow, "policy"},
	}
	g := &Governor{Root: root, Judge: fakeJudge{d: Decision{Verdict: Allow, Layer: "judge"}}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := g.Evaluate(context.Background(), session.New(root), call(tt.tool, tt.args), "")
			if d.Verdict != tt.want || d.Layer != tt.layer {
				t.Fatalf("got %s/%s, want %s/%s (%s)", d.Verdict, d.Layer, tt.want, tt.layer, d.Reason)
			}
		})
	}
}

func TestJudgeUsedForAmbiguous(t *testing.T) {
	root := "/tmp/proj"
	g := &Governor{Root: root, Judge: fakeJudge{d: Decision{Verdict: Allow, Layer: "judge", Reason: "ok"}}}
	d := g.Evaluate(context.Background(), session.New(root), call("write", `{"path":"a.txt","content":"x"}`), "")
	if d.Layer != "judge" {
		t.Fatalf("expected judge layer, got %s (%s)", d.Layer, d.Reason)
	}
}

func TestFailClosedWhenJudgeErrors(t *testing.T) {
	root := "/tmp/proj"
	g := &Governor{Root: root, Judge: fakeJudge{err: context.DeadlineExceeded}}
	d := g.Evaluate(context.Background(), session.New(root), call("write", `{"path":"a.txt","content":"x"}`), "")
	if d.Verdict != Ask {
		t.Fatalf("judge error should fail closed to ask, got %s", d.Verdict)
	}
}

func TestSessionMemory(t *testing.T) {
	root := "/tmp/proj"
	s := session.New(root)
	args := `{"path":"a.txt","content":"x"}`
	s.Allow(session.MemoryKey("write", args))
	g := &Governor{Root: root, Judge: fakeJudge{d: Decision{Verdict: Ask, Layer: "judge"}}}
	d := g.Evaluate(context.Background(), s, call("write", args), "")
	if d.Verdict != Allow || d.Layer != "memory" {
		t.Fatalf("expected memory allow, got %s/%s", d.Verdict, d.Layer)
	}
}

func TestReadOutsideCapability(t *testing.T) {
	root := "/tmp/proj"
	g := &Governor{Root: root, Judge: fakeJudge{d: Decision{Verdict: Ask, Layer: "judge"}}}

	s := session.New(root)
	if d := g.Evaluate(context.Background(), s, call("read", `{"path":"/etc/passwd"}`), ""); d.Verdict != Ask {
		t.Fatalf("before grant: got %s, want ask", d.Verdict)
	}

	s.AllowCapability(CapReadOutside)
	d := g.Evaluate(context.Background(), s, call("read", `{"path":"/etc/passwd"}`), "")
	if d.Verdict != Allow || d.Layer != "memory" {
		t.Fatalf("after grant: got %s/%s, want allow/memory", d.Verdict, d.Layer)
	}

	// The capability must not leak to mutating tools.
	if d := g.Evaluate(context.Background(), s, call("write", `{"path":"/etc/x","content":"y"}`), ""); d.Verdict == Allow && d.Layer == "memory" {
		t.Fatalf("read-outside grant must not allow writes outside root")
	}
}

func TestReadOutsideCoversSafeBash(t *testing.T) {
	root := "/tmp/proj"
	g := &Governor{Root: root, Judge: fakeJudge{d: Decision{Verdict: Ask, Layer: "judge"}}}
	s := session.New(root)

	// Without the grant, a read-only command outside the root still asks.
	if d := g.Evaluate(context.Background(), s, call("bash", `{"command":"ls /etc"}`), ""); d.Verdict != Ask {
		t.Fatalf("before grant: got %s, want ask", d.Verdict)
	}

	s.AllowCapability(CapReadOutside)

	// Safe read-only commands are covered by the grant.
	for _, cmd := range []string{"ls ../ghost", "cat /etc/hosts", "rg foo /etc"} {
		d := g.Evaluate(context.Background(), s, call("bash", `{"command":`+strconv.Quote(cmd)+`}`), "")
		if d.Verdict != Allow || d.Layer != "memory" {
			t.Fatalf("%q: got %s/%s, want allow/memory", cmd, d.Verdict, d.Layer)
		}
	}

	// Mutating or chained commands must not ride the grant.
	for _, cmd := range []string{"rm -rf /etc/x", "git push origin main", "ls /etc && rm -rf /etc/x", "curl http://x"} {
		d := g.Evaluate(context.Background(), s, call("bash", `{"command":`+strconv.Quote(cmd)+`}`), "")
		if d.Verdict == Allow && d.Layer == "memory" {
			t.Fatalf("%q: grant must not allow it", cmd)
		}
	}
}

func TestReadOutsideCoversPipelines(t *testing.T) {
	root := "/tmp/proj"
	g := &Governor{Root: root, Judge: fakeJudge{d: Decision{Verdict: Ask, Layer: "judge"}}}
	s := session.New(root)
	s.AllowCapability(CapReadOutside)

	// A quoted pipeline of read-only commands is covered by the grant.
	pipe := `grep -rn "^func [A-Z][A-Za-z]*(" ../ghost/admin/admin.go | grep -v _test`
	if d := g.Evaluate(context.Background(), s, call("bash", `{"command":`+strconv.Quote(pipe)+`}`), ""); d.Verdict != Allow || d.Layer != "memory" {
		t.Fatalf("pipeline: got %s/%s (%s), want allow/memory", d.Verdict, d.Layer, d.Reason)
	}

	// A pipeline is only covered when every stage is read-only.
	bad := `cat /etc/passwd | tee /etc/out`
	if d := g.Evaluate(context.Background(), s, call("bash", `{"command":`+strconv.Quote(bad)+`}`), ""); d.Verdict == Allow && d.Layer == "memory" {
		t.Fatalf("non-read-only pipeline must not ride the grant")
	}
}

func TestJudgeToldAboutReadOutsideGrant(t *testing.T) {
	root := "/tmp/proj"
	// A pipeline the grant does not cover (non-read-only stage) reaches the judge.
	rj := &recordingJudge{resp: Decision{Verdict: Allow, Layer: "judge"}}
	g := &Governor{Root: root, Judge: rj}
	s := session.New(root)
	s.AllowCapability(CapReadOutside)

	g.Evaluate(context.Background(), s, call("bash", `{"command":"grep x . | sort"}`), "")
	if !rj.got.ReadOutsideGranted || rj.got.ReadOutsideScope == "" {
		t.Fatalf("judge not told about the grant: %+v", rj.got)
	}
}

// Bash has no path argument; it runs in the root, so the judge must be told
// it is inside unless the command names an outside absolute or ~ path.
func TestJudgeInRootForBash(t *testing.T) {
	root := "/tmp/proj"
	tests := []struct {
		cmd  string
		want bool
	}{
		{`cd core 2>/dev/null; wc -l $(git ls-files '*.go') | sort -n | tail -40`, true},
		{`go test ./... > /dev/null 2>&1`, true},
		{`make build && ./bin/app`, true},
	}
	for _, tt := range tests {
		rj := &recordingJudge{resp: Decision{Verdict: Allow, Layer: "judge"}}
		g := &Governor{Root: root, Judge: rj}
		args, _ := json.Marshal(map[string]string{"command": tt.cmd})
		d := g.Evaluate(context.Background(), session.New(root), call("bash", string(args)), "")
		if d.Layer != "judge" {
			t.Fatalf("%q: expected judge, got %s (%s)", tt.cmd, d.Layer, d.Reason)
		}
		if rj.got.InRoot != tt.want {
			t.Fatalf("%q: in_root=%v, want %v", tt.cmd, rj.got.InRoot, tt.want)
		}
	}
}

func TestBashOutsidePathsEscalate(t *testing.T) {
	root := "/tmp/proj"
	g := &Governor{Root: root, Judge: fakeJudge{d: Decision{Verdict: Allow, Layer: "judge"}}}
	for _, cmd := range []string{`ls ~/secrets | sort`, `wc -l /etc/hosts | sort`} {
		args, _ := json.Marshal(map[string]string{"command": cmd})
		d := g.Evaluate(context.Background(), session.New(root), call("bash", string(args)), "")
		if d.Verdict != Ask || d.Layer != "policy" {
			t.Fatalf("%q: got %s/%s, want ask/policy", cmd, d.Verdict, d.Layer)
		}
	}
}

func TestInsideRoot(t *testing.T) {
	g := &Governor{Root: "/tmp/proj"}
	if !g.InsideRoot(`{"path":"a.txt"}`) {
		t.Fatal("a.txt should be inside root")
	}
	if g.InsideRoot(`{"path":"/etc/passwd"}`) {
		t.Fatal("/etc/passwd should be outside root")
	}
}

func TestModePolicy(t *testing.T) {
	root := "/tmp/proj"
	inside := `{"path":"a.txt"}`
	outside := `{"path":"/etc/x"}`

	// Bypass allows everything without consulting the judge.
	bypass := &Governor{Root: root, Mode: ModeBypass, Judge: fakeJudge{d: Decision{Verdict: Ask}}}
	if d := bypass.Evaluate(context.Background(), session.New(root), call("bash", `{"command":"rm -rf /"}`), ""); d.Verdict != Allow || d.Layer != "mode" {
		t.Fatalf("bypass should allow, got %+v", d)
	}

	folders := &Governor{Root: root, Mode: ModeFolders, Judge: fakeJudge{d: Decision{Verdict: Ask}}}
	if d := folders.Evaluate(context.Background(), session.New(root), call("write", outside), ""); d.Verdict != Allow || d.Layer != "mode" {
		t.Fatalf("folders should allow, got %+v", d)
	}

	// Plan is read-only.
	plan := &Governor{Root: root, Mode: ModePlan, Judge: fakeJudge{d: Decision{Verdict: Allow}}}
	if d := plan.Evaluate(context.Background(), session.New(root), call("read", inside), ""); d.Verdict != Allow {
		t.Fatalf("plan should allow read, got %+v", d)
	}
	if d := plan.Evaluate(context.Background(), session.New(root), call("bash", `{"command":"ls -la"}`), ""); d.Verdict != Allow {
		t.Fatalf("plan should allow read-only bash, got %+v", d)
	}
	if d := plan.Evaluate(context.Background(), session.New(root), call("write", inside), ""); d.Verdict != Deny || d.Layer != "mode" {
		t.Fatalf("plan should deny write, got %+v", d)
	}
	if d := plan.Evaluate(context.Background(), session.New(root), call("bash", `{"command":"git commit -m x"}`), ""); d.Verdict != Deny {
		t.Fatalf("plan should deny mutating bash, got %+v", d)
	}

	// Accept-edits auto-allows in-root mutations but not outside the root.
	accept := &Governor{Root: root, Mode: ModeAcceptEdits, Judge: fakeJudge{d: Decision{Verdict: Ask}}}
	if d := accept.Evaluate(context.Background(), session.New(root), call("write", inside), ""); d.Verdict != Allow || d.Layer != "mode" {
		t.Fatalf("acceptEdits should allow in-root write, got %+v", d)
	}
	if d := accept.Evaluate(context.Background(), session.New(root), call("write", outside), ""); d.Verdict != Ask || d.Layer != "policy" {
		t.Fatalf("acceptEdits must not allow outside write, got %+v", d)
	}

	// Default is unchanged: policy/judge decide.
	def := &Governor{Root: root, Judge: fakeJudge{d: Decision{Verdict: Allow, Layer: "judge"}}}
	if d := def.Evaluate(context.Background(), session.New(root), call("write", inside), ""); d.Verdict != Allow || d.Layer != "judge" {
		t.Fatalf("default should reach judge, got %+v", d)
	}
}

func TestValidMode(t *testing.T) {
	for _, m := range []string{"default", "acceptEdits", "plan", "folders", "bypass"} {
		if !ValidMode(m) {
			t.Fatalf("ValidMode(%q) = false", m)
		}
	}
	for _, m := range []string{"", "nope", "AcceptEdits"} {
		if ValidMode(m) {
			t.Fatalf("ValidMode(%q) = true", m)
		}
	}
}

func TestJudgeParse(t *testing.T) {
	d, err := parseJudge("```json\n{\"decision\":\"ask\",\"risk\":\"medium\",\"reason\":\"outside root\"}\n```")
	if err != nil {
		t.Fatal(err)
	}
	if d.Verdict != Ask || d.Risk != "medium" {
		t.Fatalf("bad parse: %+v", d)
	}
	if _, err := parseJudge("no json here"); err == nil {
		t.Fatal("expected error on non-JSON")
	}
}

var _ = json.Marshal
