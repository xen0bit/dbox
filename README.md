# dbox

A CLI coding assistant that runs every command inside the smolbox x86_64-in-WASM
sandbox (wazero), with your folder mounted read-only, and that melds a
**decision model** (LiquidAI d1, typed answers with calibrated probabilities in
one forward pass) with a small **LLM** (LFM3-1.7B via llama-server). Edits stay
in an edit buffer; `/diff` shows them and `/apply` writes them back only after
you approve.

The research log is `docs/JOURNAL.md`: every architecture tried, with its numbers.

## What works best so far

**The LLM proposes, the decision model picks** (`--arch pool --k 4 --select decide`).
LFM3 runs its own tool-calling loop, but each step samples K commands and d1
chooses which one runs (one `choice` question over the concrete commands).

| hard suite `heldout3` (20 tasks) | pass |
|---|---|
| LFM3-1.7B alone | 13 |
| LFM3 k=4, majority vote | 12–13 |
| **LFM3 k=4, d1-2B picks** | **16–17** (3 seeds; vs alone: fixed 12, broke 1) |
| d1-3B or Clef-Flash 9B picking | 17 |
| Gemma-4-E4B alone (native tool calls) | 11 |

Bigger decision models and a bigger LLM did not help; decision-model roles
other than picking the command (stopping, critic, picking the reply) did not
help either. The original decision-first "snippet flow" (`--arch flow`) is kept
for comparison.

## Requirements

- Go 1.27, the sandbox image `dist/smolbox.wasm` (`make wasm` in `vm/`/`build/`)
- d1-2B ONNX weights (downloaded to `~/.cache/pwrq/d1` on first use), ONNX Runtime (CUDA optional)
- `llama-server` (llama.cpp; `$DBOX_LLAMA_SERVER`, PATH, or `~/Projects/llama.cpp/build/bin`)
- LFM3-1.7B GGUF (`$DBOX_LLM_MODEL`, `~/.cache/dbox/models`, or `~/Projects/wsp/models`)
- Optional, in `models/` (not tracked): d1-3B, Clef-Flash, Gemma-4-E4B GGUFs

`dbox doctor` checks all of it.

## Usage

    make build                          # bin/dbox (make wasm builds the sandbox image, needs Docker)
    bin/dbox doctor
    bin/dbox --llm-url http://127.0.0.1:9944 ~/some/project   # the chat UI
    make run DIR=~/some/project LLM_URL=http://127.0.0.1:9944  # the same
    bin/dbox exec --mount DIR -- ls     # one sandboxed command

The chat is a full-screen terminal UI. It streams the LLM's reasoning and reply
as they are generated, shows d1's route, every command and file edit with its
output, the checks of d1's results, and learning as it happens; the reply shows
up before learning finishes. Edits stay in the sandbox until `/apply` (which
asks first). `/help` lists keys and commands (`/diff /apply /discard /library
/why /context /compact /trust /think /reset`); ctrl+o shows everything; esc
stops a turn. `--plain` (or a pipe) gives the line-by-line REPL. The procedure
library is per project, under `~/.local/share/dbox/projects/`.
`--trust N` (default 3): the LLM checks a procedure's results against the
project until N in a row were right, before d1 serves it alone; `--spot M`
(default 5) still checks every Mth.

### Benchmarks

Tasks live in `bench/tasks/*.yaml` (fixture, prompt, check), tagged `train`,
`heldout`, `heldout2`, `heldout3`. Held-out sets: look at aggregates only.

    bin/dbox eval run --arch pool --k 4 --select decide --name myrun heldout3
    bin/dbox eval board
    bin/dbox eval compare RUN_A RUN_B
    bin/dbox report runs/myrun

Main `eval run` flags:

| flag | meaning |
|---|---|
| `--arch flow\|pool` | snippet-graph agent, or LLM-proposes/decision-picks |
| `--k N`, `--seed S` | pool: samples per step, seed offset |
| `--select greedy\|vote\|decide` | pool: who picks the next command |
| `--stop llm\|decide\|either\|verify\|choice\|limit` | pool: who decides to stop |
| `--reply greedy\|decide` | pool: who picks the final reply |
| `--prompts act:mixed,...` | pool: LLM prompt variants; `native` / `native@URL` use the server's chat template and tool calling |
| `--decide d1\|d1-enum\|URL\|split:URL` | decision model: in-process d1-2B, or a llama.cpp `/v1/systemone` server (span reads become choices) |
| `--llm-model GGUF`, `--llm-url URL`, `--llm-server-template` | which LLM, and render with its own chat template |
| `--no-llm` | decision model only |
| `--oracle FILE`, `--deny-llm T` | ablations: stand-in text for LLM templates, or block them |
| `--grow`, `--store` | flow: self-growing learned snippet store |

Serve a bigger decision model with llama.cpp, then point `--decide` at it:

    llama-server -m models/d1-3B-Q8_0.gguf -ngl 99 --port 9941 -c 16384 -ub 4096 -b 4096
    bin/dbox eval run --arch pool --k 4 --select decide --decide http://127.0.0.1:9941 heldout3

## Layout

| path | what |
|---|---|
| `cmd/dbox` | CLI: chat, eval, exp, doctor, exec, sh |
| `internal/agent` | `agent.go` snippet flow; `pool.go` propose/pick; `grow.go` learned snippets; `oracle.go` |
| `internal/decide` | decision-model backends: in-process d1, `/v1/systemone`, span→choice `Enum`, `Split` |
| `internal/llm` | llama-server supervisor/client, ChatML, server templates, native tool calls |
| `internal/d1` | vendored from pwrq (ORT via purego; out-param stack bug fixed here) |
| `internal/sandbox` | vendored smolbox runtime + workspace/edit buffer |
| `internal/tmpl`, `templates/` | every prompt and question as versioned YAML; `active.yaml` picks versions |
| `internal/eval`, `bench/` | benchmark runner, tasks, fixtures, oracle files |
| `docs/JOURNAL.md` | experiment log |
