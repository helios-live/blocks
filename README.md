# blocks

**A native macOS coding agent.** A small Go daemon runs the agent loop and tools; a thin Swift/WebKit shell gives it a real window — no terminal UI, no Electron.

<!-- TODO: put a GIF / short video here. Side-by-side with another agent on the same task sells it best. -->
<!-- ![blocks demo](docs/demo.gif) -->

## Why

- **Smooth.** A native window with a streaming UI that stays responsive while the agent works — scrolling, long diffs and tool output don't stutter.
- **Safe by default.** In the default **LLM Judge** mode, every tool call goes through a deterministic policy engine, then an LLM judge for ambiguous calls, then an approval prompt when in doubt. Other modes: **Accept edits**, **Plan** (read-only) and **YOLO** (no prompts). The mode is set per session (Shift+Tab or the mode chip), so each tab keeps its own, YOLO included, also after a restart. Even in YOLO, shell commands run inside a macOS Seatbelt sandbox that only allows writes to the project folder and temp dirs.
- **Bring your own model.** Use any model via OpenRouter, run on your **Claude subscription** through Claude Code (blocks serves its tools to Claude Code over MCP, so the governor and sandbox still apply), or run a **local model** (Ollama and any other OpenAI-compatible server) — blocks keeps its own tools either way. The provider and its models are chosen **per session** (the model chip under the message box), so one tab can run on Claude while another runs a local model; each new session starts from the last provider and model you set.
- **Interject without cancelling.** Send a message mid-turn: long-running commands are moved to the background and your message is delivered right away.
- **Orchestrate subagents.** Spawn named workers in parallel and watch them in a current / paused / done board.
- **Prune instead of compact.** `/prune` drops old messages the model no longer needs from its context. On loc the model also marks results it is done with, and they are dropped together after an hour idle or when the context is nearly full. They stay in the chat, and the model can recall them.
- **Sessions you can find.** Full-text search across every past conversation.

## Install

### Build from source

Requirements: macOS, Xcode command line tools (`swiftc`), Go 1.26+.

```sh
git clone https://github.com/helios-live/blocks.git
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

Click the model chip under the message box and pick a backend. Keys and the local endpoint are in **Settings**.

| Backend | What you need |
|---|---|
| OpenRouter | An OpenRouter API key, which works with any model it offers |
| Claude Code | The `claude` CLI, either logged in or with a token from `claude setup-token` |
| Local | Any OpenAI-compatible endpoint on your machine, e.g. Ollama. No key needed |
| loc | The `loc` binary plus a Claude Code login; optionally an OpenRouter key for the decision judge |

### loc

Pick **loc** to run Claude Code with a single persistent JavaScript tool instead
of blocks' usual tools. One script can read files, call APIs and finish the task
in a single model turn. You need:

- the `loc` binary from the life-of-code project, either on your `PATH` or in
  `~/.local/bin`. Set `BLOCKS_LOC_BIN` to use another path.
- a Claude Code login, the same one the Claude Code backend uses. loc shares its
  token and models.
- optionally, an OpenRouter API key. With one, tool calls are judged by a decision
  model (`typesafe/jev-1.14`) that allows a call only when it is confident and
  asks you otherwise. Without one, the Claude judge is used.

Each session gets its own JS context, which lives until the session is closed or
blocks quits. The saved `store` is shared by the project's sessions, in
`.dream/store.json` inside the project.

### Local models

Pick **Local (Ollama)** and point it at an endpoint — `http://127.0.0.1:11434/v1`
by default. Blocks still owns the agent loop, tools, governor and sandbox: the
local server only supplies the model. Anything that speaks the OpenAI API works
(llama.cpp, LM Studio, vLLM, Ollama).

A 30B MoE model like `qwen3:30b-a3b` is a good fit — it carries 30B-model
knowledge at roughly 3B-model speed. Two things to know:

- **Keep the reasoning switch.** Qwen3 reasons before every answer, which is
  ruinous for a tool loop (one trivial prompt can cost 1000+ reasoning tokens).
  The `Reasoning switch` field defaults to `/no_think` and is appended to the
  system message. Ollama's own `think:false` flag is *not* used: it only stops
  Ollama parsing the reasoning out, leaving the same tokens in the visible
  content. Clearing the field is allowed if you want reasoning on; the thinking
  that then streams back never mixes into the answer (same for Claude's extended
  thinking). With the ticker on (the default) it is folded into the live
  activity line — the line previews the newest words while the model thinks, and
  clicking it opens the full log with the **Thinking** blocks and tool calls in
  order. With the ticker off it shows as a collapsible **Thinking** block above
  the answer.
- **Use a capable model.** Small local models call tools unreliably, so expect
  more mistakes with 7B–8B models than with a 30B one.

`local-ai`-style setups work as-is; just start the server first (`./start.sh`).
Blocks only talks to it when a turn runs, so it does not need to be up to launch
the app — an unreachable endpoint shows up as an error on the first message.

Settings and sessions are stored in `~/Library/Application Support/blocks`.

To give the agent standing instructions that apply to every project, write a
global instruction file. The first of these that exists is appended to the
system prompt of every turn:

- `~/.config/blocks/AGENTS.md` — blocks-specific, wins if both exist
- `~/.claude/CLAUDE.md` — reused if you already keep one for Claude Code

Only one file is read (they are not merged), and it is global rather than
per project. Edit it freely: the file is re-read on the next turn.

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
    tools/         read, write, edit, grep, glob, bash, jobs, todo, ask_user, subagent; Seatbelt sandbox
    orchestrator/  subagent lifecycle
    session/       persistence + search
    server/        HTTP API, events, MCP host
    web/           the UI (embedded into the binary)
```

## Notes for agents

- Skip the `.tmp/` folder when reading or searching the project, unless you are specifically looking for something in there (for example, scratch output or temp artifacts you or the user just created).

## Status

This is early software, so expect rough edges. Issues and PRs are welcome.

## License

[MIT](LICENSE)
