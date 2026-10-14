# blocks

**A native macOS coding agent.** A small Go daemon runs the agent loop and tools; a thin Swift/WebKit shell gives it a real window — no terminal UI, no Electron.

<!-- TODO: put a GIF / short video here. Side-by-side with another agent on the same task sells it best. -->
<!-- ![blocks demo](docs/demo.gif) -->

## Why

- **Smooth.** A native window with a streaming UI that stays responsive while the agent works — scrolling, long diffs and tool output don't stutter.
- **Safe by default.** Every tool call goes through a *governor*: a deterministic policy engine, an LLM judge for ambiguous calls, and an approval prompt when in doubt. Shell commands run inside a macOS Seatbelt sandbox that only allows writes to the project folder and temp dirs.
- **Bring your own model.** Use any model via OpenRouter, or run on your **Claude subscription** through Claude Code (blocks serves its tools to Claude Code over MCP, so the governor and sandbox still apply).
- **Interject without cancelling.** Send a message mid-turn: long-running commands are moved to the background and your message is delivered right away.
- **Orchestrate subagents.** Spawn named workers in parallel and watch them in a current / paused / done board.
- **Sessions you can find.** Full-text search across every past conversation.

## Install

### Build from source

Requirements: macOS, Xcode command line tools (`swiftc`), Go 1.26+.

```sh
git clone https://github.com/alex-eftimie/blocks.git
cd blocks
./run.sh            # builds dist/blocks.app and opens it
```

`./run.sh --dev` runs just the daemon and opens the UI in your browser, which is handy when working on the frontend.

### Prebuilt app

Download `blocks.app.zip` from [Releases](../../releases). The build is ad-hoc signed, so on first launch macOS may block it. If it does, right-click the app, choose **Open**, or run:

```sh
xattr -d com.apple.quarantine /Applications/blocks.app
```

## Setup

Open **Settings** and pick a backend:

| Backend | What you need |
|---|---|
| OpenRouter | An OpenRouter API key, which works with any model it offers |
| Claude Code | The `claude` CLI, either logged in or with a token from `claude setup-token` |

Settings and sessions are stored in `~/Library/Application Support/blocks`.

## Architecture

```
native/        Swift shell: AppKit window + WKWebView, launches the daemon
core/
  cmd/blocksd  daemon entrypoint (local HTTP, bearer-token auth)
  internal/
    agent/         agent loop, interjection, Claude Code path
    provider/      OpenAI-compatible streaming client (OpenRouter)
    claudecode/    headless Claude Code driver
    governor/      policy engine + LLM judge for tool approval
    tools/         read, write, edit, grep, glob, bash, jobs, todo, subagent; Seatbelt sandbox
    orchestrator/  subagent lifecycle
    session/       persistence + search
    server/        HTTP API, events, MCP host
    web/           the UI (embedded into the binary)
```

## Status

This is early software, so expect rough edges. Issues and PRs are welcome.

## License

[MIT](LICENSE)
