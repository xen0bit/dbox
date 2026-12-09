# dbox

A CLI coding assistant that runs every command inside the smolbox x86_64-in-WASM
sandbox (wazero), with your folder mounted read-only. An **LLM** (LFM3-1.7B or
Bonsai 27B via llama-server) drives with opencode-style tools: `bash`, `read`,
`edit`, `write`. A **decision model** (LiquidAI d1-2B, typed answers with
calibrated probabilities in one forward pass) works beside it as a **tool-call
cache**: before each LLM step it offers the likely next calls from a library of
calls seen before, and the LLM takes one with `decision(id)` (or
`decision(id, oldString, newString)` to change a value) instead of writing it.
Edits stay in an edit buffer; `/diff` shows them and `/apply` writes them back
only after you approve.

The research log is `docs/JOURNAL.md`: every architecture tried, with its numbers.

## How the cache works

- **Templates.** Every call is generalized: programs, subcommands, flags and
  operators stay literal; values become typed holes (`git diff ⟨path⟩`,
  `python3 -m pytest ⟨path⟩ -x -q`, `read .go`). Templates have a family, and
  the library counts which template follows which (the graph).
- **Library.** A SQLite file per project (`library.db`, its own calls with
  their arguments), with a **seed** attached (`~/.cache/dbox/seed.db`:
  templates, transitions and requests harvested from opencode sessions, no
  arguments).
- **Each step:** code narrows (the templates that followed the last call, or
  that began similar requests; their holes filled from this project's earlier
  calls, the last outputs and the request), then one d1 request ranks about 15
  concrete calls (~70 ms). Only status, build, test, lint and verification
  commands, and edits that apply now, are offered; exploration (`ls`, `rg`,
  `grep`, `cat`), one-off scripts and state-changing commands are not. The top
  3 are appended to the newest message as `<fast_decisions>`; tools and earlier
  messages never change, so the prompt cache holds. Every call made is added to
  the library; templates offered 8 times and never taken stop being offered. A
  turn that ends stuck is unlearned.
- **Turn policy:** `answer` (one call, no tools), `inspect` (read-only), `run`
  (run commands/tests, no edits) or `change` (the full loop). Code classifies
  the clear cases; d1 chooses an ambiguous one. A read-only turn that tries to
  edit is stopped and reports the last real result.

Build the seed from opencode databases, and measure the cache on held-out
sessions:

    make seed                           # bin/dbox seed corpus/*.db
    bin/dbox cache eval -d1 -sessions 100 corpus/opencode.db

## Requirements

- Go 1.27; Docker for `make wasm` (the sandbox image `dist/smolbox.wasm`)
- d1-2B ONNX weights (downloaded to `~/.cache/pwrq/d1` on first use), ONNX Runtime (CUDA optional)
- `llama-server` (llama.cpp; `$DBOX_LLAMA_SERVER`, PATH, or `~/Projects/llama.cpp/build/bin`)
- LFM3-1.7B GGUF (`$DBOX_LLM_MODEL`, `~/.cache/dbox/models`, or `~/Projects/wsp/models`)

`dbox doctor` checks all of it.

## Usage

    make build                          # bin/dbox
    make wasm                           # the sandbox image (Docker; bash, rg, python3 inside)
    make run                            # the chat UI on an empty scratch/ folder, LFM3 at full context
    make run DIR=~/some/project LLM_URL=http://127.0.0.1:9944
    bin/dbox exec --mount DIR -- ls     # one sandboxed command

The chat is a full-screen terminal UI. It streams the LLM's reasoning and reply,
shows d1's offers, every command and file edit with its output (a call taken
from d1 is marked `d1`). Edits stay in the sandbox until `/apply` (which asks
first). `/help` lists keys and commands (`/diff /apply /discard /library /why
/context /compact /think /reset`); ctrl+o shows everything; esc stops a turn.
`--plain` (or a pipe) gives the line-by-line REPL. The library is per project,
under `~/.local/share/dbox/projects/`; `--no-learn` uses it without adding.
`--no-cache` runs the LLM alone (for A/B), `--seed N` makes a run repeatable,
and `--no-policy` classifies a turn with code only.

### Benchmarks

Tasks live in `bench/tasks/*.yaml` (fixture, prompt, check).

    bin/dbox eval run --arch cache --name myrun return_tasker   # the LLM with d1's offers
    bin/dbox eval run --arch loop --name base return_tasker     # the LLM alone
    bin/dbox eval board
    bin/dbox eval compare RUN_A RUN_B

## Layout

| path | what |
|---|---|
| `cmd/dbox` | CLI: chat (TUI and plain), seed, cache eval, eval, doctor, exec |
| `internal/agent` | the LLM loop, the cache's offers and `decision` (`fast.go`), compaction |
| `internal/cache` | templates (`shape.go`), the SQLite library, seeding, suggesting, offline eval |
| `internal/tools` | bash, read, edit, write after opencode (edit's matching in `edit.go`) |
| `internal/decide` | decision-model backends: in-process d1, `/v1/systemone` |
| `internal/llm` | llama-server supervisor/client, streaming, tool calls |
| `internal/d1` | vendored from pwrq (ORT via purego) |
| `internal/sandbox`, `guest/`, `vm/` | smolbox runtime + workspace/edit buffer; the guest agent and image |
| `internal/eval`, `bench/` | benchmark runner, tasks, fixtures |
| `docs/JOURNAL.md` | experiment log |
