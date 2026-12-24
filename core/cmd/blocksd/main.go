// Command blocksd is the agent daemon. It binds a local port, prints a
// handshake line on stdout, and serves the HTTP + SSE API.
package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/helios-live/blocks/core/internal/agent"
	"github.com/helios-live/blocks/core/internal/server"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// config reads the environment.
func config(root string) server.Config {
	// Models are left empty unless explicitly set: a non-empty default here
	// would always beat the saved setting in server.New(), so the user's
	// persisted choice could never take effect across restarts.
	cfg := server.Config{
		APIKey:     os.Getenv("OPENROUTER_API_KEY"),
		BaseURL:    env("BLOCKS_BASE_URL", "https://openrouter.ai/api/v1"),
		ChatModel:  os.Getenv("BLOCKS_MODEL"),
		JudgeModel: os.Getenv("BLOCKS_JUDGE_MODEL"),
		Root:       root,
		Strict:     os.Getenv("BLOCKS_STRICT") == "1",
		// Local provider (Ollama and friends). Left empty unless set so the
		// saved setting wins, and the reasoning switch stays untouched unless
		// explicitly given: an empty value is a valid choice.
		Provider:        os.Getenv("BLOCKS_PROVIDER"),
		LocalBaseURL:    os.Getenv("BLOCKS_LOCAL_URL"),
		LocalChatModel:  os.Getenv("BLOCKS_LOCAL_MODEL"),
		LocalJudgeModel: os.Getenv("BLOCKS_LOCAL_JUDGE_MODEL"),
	}
	if v, ok := os.LookupEnv("BLOCKS_LOCAL_REASON"); ok {
		cfg.LocalReason, cfg.LocalReasonSet = v, true
	}
	return cfg
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "run" {
		if err := runScript(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "blocksd:", err)
			os.Exit(1)
		}
		return
	}
	// Usage: blocksd [--loc-no-instructions] [root]
	// --loc-no-instructions keeps ~/.config/blocks/AGENTS.md / ~/.claude/CLAUDE.md
	// out of the loc provider's prompt (other backends still get it).
	root := ""
	for _, a := range os.Args[1:] {
		switch a {
		case "--loc-no-instructions", "-loc-no-instructions":
			agent.LocIgnoreInstructions = true
		default:
			if root == "" {
				root = a
			}
		}
	}
	if root == "" {
		root = os.Getenv("BLOCKS_ROOT")
	}

	srv := server.New(config(root))

	addr, err := srv.Listen()
	if err != nil {
		fmt.Fprintln(os.Stderr, "blocksd: listen:", err)
		os.Exit(1)
	}

	handshake, _ := json.Marshal(map[string]any{
		"port":  addr.(*net.TCPAddr).Port,
		"token": srv.Token(),
	})
	fmt.Println(string(handshake))
	os.Stdout.Sync()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	srv.Flush() // keep turns still running
}
