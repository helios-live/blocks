package tools

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestJSFolderRequest runs a real loc: fs.request mid-script must reach the
// asker, and the grant must go back to loc before the script's result arrives.
func TestJSFolderRequest(t *testing.T) {
	if _, err := exec.LookPath(LocBin()); err != nil {
		t.Skip("loc not installed")
	}
	for _, tc := range []struct {
		choice, want string
	}{
		{grantOnce, "true|outside content"},
		{grantDeny, "false"},
	} {
		t.Run(tc.choice, func(t *testing.T) {
			root := tmpRoot(t)
			outside, _ := filepath.EvalSymlinks(t.TempDir())
			os.WriteFile(filepath.Join(outside, "x.txt"), []byte("outside content"), 0o600)
			asked := 0
			ctx := WithAsker(context.Background(), func(ctx context.Context, qs []Question) ([]Answer, error) {
				asked++
				if len(qs) != 1 || !strings.Contains(qs[0].Question, outside) || !strings.Contains(qs[0].Question, "need it") {
					t.Errorf("question: %+v", qs)
				}
				return []Answer{{Choices: []string{tc.choice}}}, nil
			})
			code := "var ok = fs.request(" + strconv.Quote(outside) + ", 'need it'); ok ? ok + '|' + fs.read(" + strconv.Quote(filepath.Join(outside, "x.txt")) + ") : String(ok)"
			args, _ := json.Marshal(map[string]string{"code": code})
			r := JSTool{}.Run(ctx, root, args)
			t.Cleanup(func() {
				enginesMu.Lock()
				e := engines[root]
				enginesMu.Unlock()
				if e != nil {
					dropEngine(root, e)
				}
			})
			if asked != 1 {
				t.Fatalf("asked %d times", asked)
			}
			if r.Error || !strings.Contains(r.Output, tc.want) {
				t.Fatalf("output %q err=%v", r.Output, r.Error)
			}
		})
	}
}
