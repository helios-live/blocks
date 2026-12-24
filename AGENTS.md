# Notes for agents

Guidance for AI agents (and humans) working in this repo.

## Read this first

- **Skip `.tmp/` when reading or searching the project** — don't glob, grep or open
  files under `.tmp/` unless you are specifically looking for something there (scratch
  output, temp artifacts, or something you or the user just put there). It is
  gitignored scratch space, so its contents are noisy and often stale.
- Skip `dist/` the same way: it is build output (`dist/blocks.app`), not source.
- `core/blocksd` is a compiled binary that `run.sh --dev` writes; ignore it too.

## Layout

```
native/            Swift shell: AppKit window + WKWebView, launches the daemon (native/main.swift)
core/
  cmd/blocksd/     daemon entrypoint (local HTTP, bearer-token auth)
  internal/
    agent/         agent loop, interjection, Claude Code path
    provider/      OpenAI-compatible streaming client (OpenRouter or a local server)
    claudecode/    headless Claude Code driver
    governor/      policy engine + LLM judge for tool approval
    tools/         read, write, edit, grep, glob, bash, jobs, todo, ask_user, subagent; Seatbelt sandbox
    orchestrator/  subagent lifecycle
    session/       persistence + search
    server/        HTTP API, events, MCP host
    web/           the UI (embedded into the binary via embed.go)
tools/             standalone dev scripts (e.g. CDP scroll test)
*.html             UI layout/mode prototypes kept at the root
```

## Model backends

Four providers, all sharing one agent loop, tool registry, governor and
sandbox. The provider only supplies the model:

| `Provider` | Client | Notes |
|---|---|---|
| `openrouter` | `provider.Client` | default; needs an API key |
| `claude` | `claudecode.Runner` | blocks serves its tools over MCP; own models and token |
| `local` | `provider.Client` | any OpenAI-compatible endpoint (Ollama, llama.cpp, LM Studio, vLLM); no key |
| `loc` | `claudecode.Runner` (`Loc: true`) | Claude Code in loc tool mode; Claude's token and models; only tool is `js` |

Adding a provider touches the same five places every time: the constants and
`validProvider` in `server.go`, `Server.backend`, the `/config` GET+POST shapes,
`settings.go`, and the provider `<select>` in `web/app.js`.

Provider and model selection is **per session**. `session.LLM` holds one
session's provider and models; the server's `cfg`/`store` provider+model fields
are the *global template* a new session copies at creation. `Server.backend`
resolves the effective wiring with `llmFor(sess)` (the session's own `LLM`, else
the template) and the governor's judge follows it. Credentials (API key, Claude
token), theme and `strict` stay process-wide. `/config` takes an optional
`session_id`; with it the model fields apply to (and are read from) that session,
and the change also becomes the template for the next new session.

Two local-provider details worth preserving:

- `LocalReason` (default `/no_think`) is stamped into the **system message** by
  `provider.ChatRequest.MarshalJSON`, not sent as a request field. Ollama's
  `think:false` / `reasoning_effort` flags only stop it *parsing* the reasoning
  block out, leaving the same tokens in the visible content — the worst of both
  worlds. Qwen3's own `/no_think` switch is what actually helps. The value is a
  pointer in settings so "cleared" is distinguishable from "never set".
- The local catalogue is fetched live and deliberately not cached: it changes
  whenever the user pulls a model, and it must not share OpenRouter's cache.

### The loc provider

`loc` is Claude Code driven the way the life-of-code project drives a model: one
persistent JavaScript tool instead of blocks' tool set. Worth knowing:

- **Binary.** `tools.LocBin` looks for `$BLOCKS_LOC_BIN`, then `loc` on `PATH`,
  then `~/.local/bin`, `/opt/homebrew/bin` and `/usr/local/bin` — an app opened
  from Finder has a bare `PATH`, so don't drop the fallbacks.
- **One engine per session.** `tools.JSTool` keeps one long-lived `loc -engine`
  process per session (subagents get their own) and talks JSON lines to it, so
  variables survive between calls and turns, and a long script holds up only its
  own session. A cancelled turn or a broken pipe kills the process and the next
  call starts a fresh one; cancelling a call that is still waiting its turn does
  not. Only sessions on the tab bar may have an engine:
  `register` opens one's right to it (`tools.OpenJS`), and closing the tab
  (`sessionState.shutdown`) ends its engine, subagents and background jobs. The `store` in `<root>/.dream/store.json` is shared by the project's
  engines, so loc must lock and reread it (a loc built before 2026-12-22 loses
  other sessions' values).
- **Prompt.** When `cc.Loc` is set, `runClaude` offers only `js` and takes the
  system prompt from `loc -prompt -root <root>`.
- **finish.** A script that calls `finish(answer)` returns output starting with
  `tools.FinishedPrefix`; `runClaude` shows the answer at once and drops the
  model's closing "ok" message.
- **Judge.** With an OpenRouter key set, `Server.backend` uses
  `governor.DecisionJudge` (OpenRouter Decisions API, `typesafe/jev-1.14`): a
  choice question with a probability per option, and `allow` only when it is at
  least 60% sure, else `ask`. Without a key it falls back to the Claude judge.
- **UI.** `viaClaude` in `app.js` makes `loc` share Claude's token and model
  lists; the OpenRouter key field is shown for it too (for the judge).

Environment overrides (all optional; a saved setting always wins):
`BLOCKS_PROVIDER`, `BLOCKS_LOCAL_URL`, `BLOCKS_LOCAL_MODEL`,
`BLOCKS_LOCAL_JUDGE_MODEL`, `BLOCKS_LOCAL_REASON`, `BLOCKS_LOC_BIN`, plus the existing
`BLOCKS_ROOT`, `BLOCKS_BASE_URL`, `BLOCKS_MODEL`, `BLOCKS_STRICT` and
`OPENROUTER_API_KEY`.

## Saving a running turn

A session is saved throughout a turn, not only at its end. `autosave`
(`server/autosave.go`) mirrors the turn's events into `Session.Draft` (streamed
text, running calls and their output), saves after each step and every 2 s while
text streams, and `Server.Flush` saves once more on SIGTERM (Cmd+Q). Appending an
assistant message clears the draft it replaces. On resume, or after a stop or
error, `Session.Settle` folds the draft into ordinary messages and gives every
unanswered tool call a result; the turn is not continued by itself.

## Pruning

Pruning drops old messages from what the model is sent, not from the session.
`Message.Pruned` holds the note sent instead; `SnapshotForModel` swaps it in, and
the `recall` tool (listed only once something is pruned) returns the original.

- **On loc**, the model marks what it is done with. Each js result ends with
  `[message_id: N]`, and the js tool's `message_ids` names the used-up ones.
  `Agent.maybePrune` drops them all together before a message is sent, when the
  chat's prompt cache has expired (`cacheLife`, an hour since its last model
  call) or the context is past 80% of the window (`pruneAt`). Never mid-turn:
  each prune costs the cache from that point on. `editClaude` edits Claude Code's
  saved copy of the conversation; if it can't, the pruned transcript is replayed
  into a new one.
- **By hand:** `/prune` or `POST /prune` asks the session's model what to drop in
  a separate call (`pickPruned`). It works on every provider, and is the only way
  to prune on the ones other than loc.
- **Off limits:** everything the user wrote and, unless the model marked it
  itself, the last two turns.
- **In the chat:** a `pruning` event starts a spinning line and `pruned` settles it
  (count and tokens freed, or `text` when it failed). A prune that finds
  nothing removes the line. The line is not saved with the session.
- **Measuring:** `blocksd run -window N -root DIR -out DIR prompts.json` plays a
  list of prompts in a session of its own and writes what each turn used, pruned
  and recalled to `turns.jsonl`. It uses the saved provider and model; calls that
  need approval are refused.
- **Claude Code** keeps its own copy of the conversation, so a picked prune clears
  `ClaudeSessionID` and the next turn replays the pruned transcript into a new one.

## Global instructions

The user's own house rules are loaded from the first of these that exists with
non-empty content, and appended to the system prompt of every turn:

1. `~/.config/blocks/AGENTS.md` (blocks-specific, so it wins)
2. `~/.claude/CLAUDE.md` (the file Claude Code users already have)

`agent.LoadInstructions` does the lookup, `Agent.Instructions` carries the
result, and `RunPrompt` appends it to the built-in `defaultSystem` rather than
replacing it — an explicit `Agent.System` stays the base. Subagents inherit the
same file through `subagentRunner.instr`. Only one file is used: the pair is not
merged. `applyConfig` re-reads it, so editing the file takes effect on the next
turn without a restart, and `GET /config` reports `instructions_path` so the
Settings UI can show which one is in force. Content is capped at 64 KiB.

Claude Code keeps a conversation's first system prompt on `--resume` (a new
`--system-prompt` or `--append-system-prompt` is ignored). So `runClaude` records
a fingerprint of the prompt each conversation has seen (`Session.ClaudeSystem`)
and, when it differs, sends the current prompt once inside the next user message
as a `<system-reminder>` (`systemUpdate` in `agent/claude.go`).

Note this is *global*, not per project: there is no lookup of the project's own
`AGENTS.md`. The Claude Code backend is launched with `--setting-sources ""`,
which still keeps Claude's native `CLAUDE.md` handling off so blocks behaves the
same everywhere.

## Commands

Run everything from the repo root unless noted.

```sh
./run.sh                  # build dist/blocks.app and open the native window
./run.sh --dev            # daemon only + UI in the browser; logs to /tmp/blocks-dev.log
./build-macos.sh          # build the .app without launching it

cd core
go build ./...            # compile the daemon
go test ./...             # run the Go test suite
gofmt -l .                # check formatting (should print nothing)
go vet ./...
```

The Go module lives in `core/` (module `github.com/helios-live/blocks/core`), not at the
root, so `go` commands need `cd core` first. Requirements: macOS, Go 1.26+, `swiftc`
for the native shell.

## Conventions

- Go: standard library first. The only third-party dependency is
  `github.com/bmatcuk/doublestar/v4`; don't add more without a good reason.
- Tests: plain `testing` with table-driven cases — no assertion libraries.
  Some server tests hit live services (`TestClaudeCodeEndToEnd`, subagent and
  `TestServerJudgeDenialFeedsBack`), so `go test ./...` can hang on a machine
  without them; run `go test ./internal/<pkg>/` while iterating. Note the tools
  package's bash tests need a Seatbelt-permitting shell and fail under a sandbox.
- Every tool the agent can call lives in `core/internal/tools/` and must go through
  the governor + Seatbelt sandbox; keep that contract when adding or editing tools.
- The web UI is vanilla JS/CSS embedded from `core/internal/web/` — no build step and
  no bundler, so keep edits dependency-free.
- Never commit `dist/`, `.tmp/`, `*.log`, or the compiled `core/blocksd`.
