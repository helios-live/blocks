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

	"github.com/alex/blocks/core/internal/server"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func main() {
	root := ""
	if len(os.Args) > 1 {
		root = os.Args[1]
	}
	if root == "" {
		root = os.Getenv("BLOCKS_ROOT")
	}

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
	}

	srv := server.New(cfg)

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
}
