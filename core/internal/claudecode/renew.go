package claudecode

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// RenewLogin makes Claude Code refresh its own saved login. The CLI only does
// that when it calls the API, so this sends a minimal Haiku prompt. Every token
// in the environment is dropped: with one set, the CLI ignores the saved login.
func RenewLogin(ctx context.Context) error {
	r := &Runner{}
	args := append(baseArgs(DefaultJudgeModel, "Reply ok."), "--no-session-persistence")
	cmd := exec.CommandContext(ctx, r.bin(), args...)
	cmd.Dir = os.TempDir()
	for _, kv := range r.env() {
		if !strings.HasPrefix(kv, "CLAUDE_CODE_OAUTH_TOKEN=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Stdin = strings.NewReader("ok")
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("renew claude login: %w", err)
	}
	return nil
}
