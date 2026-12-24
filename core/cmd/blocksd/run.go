package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/helios-live/blocks/core/internal/agent"
	"github.com/helios-live/blocks/core/internal/server"
)

// runScript plays a list of prompts in a new session, without the app:
//
//	blocksd run [flags] prompts.json
//
// prompts.json is an array of strings; "@new" starts a new session and
// "@pause 10m" waits.
func runScript(args []string) error {
	fl := flag.NewFlagSet("run", flag.ExitOnError)
	root := fl.String("root", ".", "project folder")
	window := fl.Int("window", 0, "context window to assume, in tokens")
	out := fl.String("out", "", "folder for the results")
	bare := fl.Bool("loc-no-instructions", false, "leave the global instruction file out of loc's prompt")
	noPrune := fl.Bool("no-prune", false, "never prune on loc")
	usage := fl.Bool("usage", false, "record the Claude plan's usage")
	maxPct := fl.Float64("max", 0, "with -usage: stop once the 5-hour limit is this full, in percent")
	fl.Parse(args)
	if fl.NArg() != 1 || *out == "" {
		return fmt.Errorf("usage: blocksd run -out DIR [-root DIR] [-window N] [-loc-no-instructions] [-no-prune] [-usage [-max PCT]] prompts.json")
	}
	data, err := os.ReadFile(fl.Arg(0))
	if err != nil {
		return err
	}
	var prompts []string
	if err := json.Unmarshal(data, &prompts); err != nil {
		return fmt.Errorf("%s: %w", fl.Arg(0), err)
	}
	dir, err := filepath.Abs(*root)
	if err != nil {
		return err
	}
	agent.LocIgnoreInstructions = *bare
	agent.LocNoPrune = *noPrune

	srv := server.New(config(dir))
	if _, err := srv.Listen(); err != nil { // Claude Code reaches the tools here
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return srv.Run(ctx, server.RunSpec{Root: dir, Window: *window, Out: *out, Usage: *usage, MaxPct: *maxPct, Prompts: prompts})
}
