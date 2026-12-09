# AGENTS.md

Notes for coding agents working on dbox.

## Read first

- **`GOAL.md`** covers the long-term goal, the principles, the architecture as built, and the next steps.
- **`docs/JOURNAL.md`** records every experiment with its numbers and findings. Add a dated entry for each change of direction, each run, or each finding.

In short: a small local LLM drives a chat with `bash`, `read`, `edit` and `write`. The decision model d1 is a tool-call cache. It offers calls this project made before in a `<fast_decisions>` block. The LLM takes one with `decision(id)` or changes one with `decision(id, oldString, newString)`.

## Layout

| Path | What |
|---|---|
| `cmd/dbox` | CLI: `chat` (TUI), `seed`, `cache eval`, `doctor`, experiments |
| `internal/agent` | the chat loop, offers and forcing (`fast.go`), malformed-call recovery, compaction |
| `internal/cache` | SQLite library: templating (`shape.go`), seeding (`harvest.go`), candidates (`suggest.go`, `recall.go`, `edits.go`), d1 relevance, offline eval |
| `internal/tools` | opencode-style `read`, `edit`, `write`, `bash` |
| `internal/llm` | llama-server client (chat, forced call prefix) |
| `internal/trace` | session traces (JSONL) |
| `guest/smolagentd`, `vm/` | the sandbox VM (smolbox WASM); containment only |
| `bench/tasks` | benchmark and return-visit suites |

## Commands

```sh
make build                                   # bin/dbox
make test-short                              # quick tests, no sandbox
make wasm                                    # build dist/smolbox.wasm (needs docker)
DBOX_WASM=$PWD/dist/smolbox.wasm go test ./...   # full tests (= make test)
make vet
make run [DIR=~/src/thing] [LLM_URL=…]       # chat TUI; default LLM is LFM3-1.7B on an empty scratch/
make seed                                    # dbox seed corpus/*.db → ~/.cache/dbox/seed.db
bin/dbox cache eval [-warm]                  # offline hit-rate eval on held-out sessions
```

Where things live at runtime:

- Chat traces go in `~/.local/share/dbox/traces/<session>.jsonl`.
- Each project's library is in `~/.local/share/dbox/projects/<name>-<hash>/library.db`.
- The seed is `~/.cache/dbox/seed.db`.

## Rules

### Privacy (hard)

- `corpus/` is the user's private security-engagement history. It is processed locally only.
- `corpus/` and the seed it produces (`~/.cache/dbox/seed.db`) are never committed and never sent to any outside service.
- The seed stores no raw arguments.
- Do not read the `credential` or `account` tables in the corpus databases.
- Never put the user's personal details in requests to outside services.

### Git and files

- Commit only when asked. On `main`, branch first if the user wants a PR.
- Never write outside the repo, for example to a folder on the host, without approval.
- Logs from runs go in `runs/_logs/`. Scratch files go in a temp directory, not the repo root.
- Kill processes by explicit pid, never by name pattern.

### How to judge the cache

- **Read the traces call by call.** After any change to offers, forcing or learning, replay a realistic session, then read the trace. A realistic session includes chat-only messages, an empty folder, and a real project with repeated build and test work. Report calls taken and useful, taken and useless, failed, and looping. Uptake numbers alone have hidden forced junk before.
- **Offer only where it saves output:** bash status, build and test commands, and edits that apply to the file as it is now. Don't offer reads, exploratory searches or one-off scripts.
- **Offer only real calls**, ones this project actually made. Seed templates rank offers but never invent calls.
- **Keep the prompt cache intact.** The tool list and the system prompt are fixed for a session. Offers go only on new content, and history is not rewritten, except for the documented `keepFull` and decision rewrite.
- **Gate forcing strictly**, as described in `GOAL.md`. A loose gate made the user's session "awful".
- **Code decides; d1 judges.** Write d1 questions with the TypeSafe craft: one concrete judgment per question, and state a person could answer from. Keep all question wording in one place.
- **Prove before swapping models.** Don't tune for a benchmark. A failure that is the LLM's own capability is reported as that, and not patched over in the cache.

### Working style

- Fixes, refactors and experiments that serve the current task need no go-ahead.
- Inspect long runs early, and kill and fix a run that is clearly tainted rather than letting it finish.
- Write plainly in docs and journal entries: what was done, the numbers, and what is still open.
