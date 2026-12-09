# dbox: goal and plan

## Long-term goal

A local coding assistant where a small LLM does the thinking and a decision model (d1) removes the work that doesn't need thinking.

The LLM drives a normal chat with four tools: `bash`, `read`, `edit` and `write`. Most of an agent's tool calls are not new. They are the status command it ran five minutes ago, the build it runs after every edit, or the same edit made again with another value. Generating those calls token by token is slow on a small local model, and it is where small models make silly mistakes.

d1 acts as a **tool-call cache** beside the LLM:

- At each step it offers the calls this project is likely to make next, taken from a library of calls it has already made.
- The LLM takes an offer with `decision(id)` in a few tokens, or adjusts one with `decision(id, oldString, newString)`.
- A wrong offer costs almost nothing, because the LLM ignores it.
- A taken offer saves the generation.
- An adjusted offer records exactly which literal varies, and that teaches the library.

The library starts from a seed built from past agent sessions and grows with each project. Over time a returning user's routine work (build, test, status, repeated edits) should cost the LLM only a few tokens per step, while exploratory work stays entirely with the LLM.

The end state runs on a real host. The sandbox (smolbox WASM VM) is containment for development, not part of the design. No brute-force or speculative execution: d1 offers, and the LLM decides.

### What success looks like

- **Routine calls are taken, not written.** Repeated status, build and test commands, and edits revised through `decision`, cost a few generated tokens instead of a whole call.
- **Every taken call works and makes sense.** It succeeds and is a sensible step for the request. Uptake rate alone is not success: high uptake once hid forced junk. The cache is judged by reading traces call by call.
- **The cache never makes a session worse.** It must not cause loops, junk on chat messages, offers that fail, or delays the user can feel.
- **Better on the return visit.** On repeated work, the same tasks pass at the same or a higher rate, in less wall time and with fewer LLM-generated tokens, than with no cache.

## Principles and hard constraints

- **The LLM drives; d1 only offers.**
  - d1 answers narrow typed questions: rank these candidates, and is this call a step toward the request.
  - Code makes the decisions: what is a candidate, what is shown, what is forced, and what is learned.
  - d1 questions follow the TypeSafe craft (one judgment per question, state that passes the human test).
- **Offer only where it saves output.**
  - `read` stays with the LLM: it is cheap to write, and its output can't be cached.
  - Offers are bash status, build and test commands, and edits from this project that apply to the file as it is now.
  - Exploratory searches and one-off scripts are not worth offering.
- **Only real calls.** Offers are calls this project actually made, plus its own edits. Seed templates rank them but never generate calls from context values. A guessed `mkdir` once created a folder.
- **The prompt cache is sacred.**
  - The tool list (`bash`, `read`, `edit`, `write`, `decision`) and the system prompt never change during a session.
  - Offers are appended only to new content: the turn's user message, or a tool result.
  - History is never rewritten, with two exceptions:
    - long old outputs are shortened (`keepFull`);
    - a call the LLM wrote that matches an offer is kept as that `decision`, as if the LLM had chosen it.
- **d1 works within a fixed time budget.** If d1 isn't done in time, the step runs without offers. Measured: about 75–80 ms per step.
- **Minimal tools.** The tools are opencode-style `bash`, `read`, `edit` and `write`, plus `decision`. Each d1 question sees only the state it needs.
- **The library grows by itself.** It is a seed that the project grows with its own calls. There are no broad hand-written procedures, and no benchmark-tuning.
- **Privacy.**
  - The corpus is private: the user's security-engagement history.
  - It is processed locally only.
  - The seed it produces (`~/.cache/dbox/seed.db`) is never committed and never sent to any outside service.
  - The seed stores no raw arguments.
  - `corpus/` is gitignored.

## Architecture (as built)

- **Tools** (`internal/tools`)
  - The tools are opencode v1 `read`, `edit` (with opencode's match tiers and error texts), `write`, and `bash`, which is real bash in the sandbox.
  - `bash` refuses background commands (`&`, `nohup`, `setsid`) and points to `timeout N` instead.
- **Agent loop** (`internal/agent`)
  - The LLM chats with the tools above plus `decision`, and offers arrive in a `<fast_decisions>` block.
  - A malformed call (prose plus half-written tool markup) is recovered (`recover.go`).
  - A command that gives the same output a 4th time ends the turn with a note to the user ("stuck").
  - The conversation is compacted when the context fills.
- **Library** (`internal/cache`, SQLite, pure Go)
  - The project `library.db` is attached to the global seed.
  - Calls become templates: programs, subcommands, flags and operators stay literal, and values become typed holes.
  - Each template has a family (`git diff`, `python3 -m pytest`).
  - The library also records transition edges, bash descriptions, and which first call followed which request (FTS5).
  - Projects keep concrete instances; the seed keeps none.
- **Seeding:** `dbox seed corpus/*.db`.
  - It reads opencode v1 and v2 histories.
  - opencode `grep` and `glob` calls become `rg`.
  - The current seed holds 24.9k sessions, 642k calls, 93k templates (15k kept), in 22 MB.
- **Offers at each step**
  1. **Candidates** come from code and SQL: edge successors, concrete instances, recall (earlier commands whose values the moment names), and edits that apply now. Only offerable families are considered — status, build, test, lint and verification commands, plus edits; exploration (`ls`, `cat`, `rg`, `grep`, `find`), one-off scripts and state-changing commands are never offered.
  2. **Filter:** an offer is dropped if:
     - it can't be cached (background or multi-line);
     - it failed this turn;
     - it was passed over 3 times this turn;
     - it gave the same output twice this session;
     - it was already made this turn, and no file has changed since.
  3. **Rank:** d1 ranks the candidates, then a d1 relevance noul per offer asks "is this a step toward the request?".
  4. **Show** offers that score at least 0.3, up to 3 per step.
- **Forced start** (optional, `--force`)
  - When the top offer is very likely, the step's reply is started as a `decision` call through llama-server `continue_final_message`, so the LLM writes only the id (or 0 to pass).
  - Forcing requires all of these:
    - relevance ≥ 0.8;
    - no failed step just before;
    - the offer names what the request names;
    - the call has succeeded 2+ times in this project.
- **Turn policy** (`internal/agent/policy.go`): code classifies the request as `answer`, `inspect`, `run` or `change`; an ambiguous request gets one d1 choice over the four, with a 0.6 confidence floor. `answer` is one LLM call with no tools; `inspect`/`run` are read-only with a 12-step budget; `change` is the full loop. A read-only turn that tries to edit is stopped with a deterministic report of the last real result, not a per-call veto.
- **Learning** happens after each call that works:
  - template counts and edges are bumped;
  - instances are stored;
  - the shown, taken and edited counts are updated.
  - Forced takes and failed calls are not learned.
  - A turn that ends `stuck` or `step_limit` is unlearned (instance, template and edge counts rolled back).
- **Offline eval:** `dbox cache eval` replays held-out sessions, with `-warm` for returning projects.

## Where it stands (2026-12-03, after the prompt/policy/span build)

**Done**

- Phases 1, 2 and 4 of the original plan are done:
  - the opencode-style tools and real bash;
  - the SQLite library and the corpus seed;
  - offers at runtime, the `decision` tool, and learning.
- Phase 5, the offline eval:
  - Warm v1 projects: 18% of bash calls were made before in the same project; 7% are exactly among the offered candidates.
  - d1 puts most reachable hits in its top 3, at about 80 ms per step.
  - v2 bash is mostly one-off scripts, which leave nothing to cache.
- The safety and scope work:
  - relevance gating, real calls only, no repeats of failed calls, malformed-call recovery, background refusal, the loop breaker;
  - offer scope: only status/build/test/lint/verify families and edits; exploration is never offered;
  - a turn policy (`answer` / `inspect` / `run` / `change`) with an answer-only fast path and a read-only hard stop;
  - `cache.Spans`: the line of the file just read, offered as a value edit;
  - stuck/step-limit turns are unlearned; `a.same` clears when output changes.
- The system prompt now adapts OpenCode v2's Build prompt and states the sandbox, `/work`, and that tool calls really run; the first Python test run no longer tries `go test`.

**What the live runs show (LFM3, 1.7B)**

- **The prompt and fixed examples are a major lever.** On pyproj, same seed: no cache 31 LLM calls / 1,870 tokens / 26 steps / 103 s; cache + examples 20 / 1,077 / 15 / 61 s, same final code. Cache without examples was 31 / 1,750 / 26 / 85 s and over-fixed. Keep the examples.
- **LFM3 does take offers, mostly through history rewrite.** It rarely writes `decision(id)` itself; a call it writes that matches an offer is kept as one. The span offer is generated and rewritten, so it does not save generation yet.
- **The cache can still get in the way if scope is loose.** `ls -R` offers at 0.97-0.99 were taken in the polluted scratch library. The whitelist removes them. A read-only turn that tries to edit is now stopped and reports the last real result; the earlier per-call veto caused a 37-step/201 s flail.
- **The d1 policy is weak on ambiguous requests.** "Continue" chose `answer` at 0.52; the 0.6 confidence floor now falls back to the code policy (`change`).
- **Many failures remain model capability** (wrong language, guessed paths, unasked fixes), not the cache.

**Not yet verified live**

- The stuck-turn unlearn is unit-tested only.
- The span offer has not yet made the model take `decision` instead of writing the edit.
- Nothing is committed yet.

## Next steps, in order

1. **Forced revisions.** Prefill the decision with the span's old text and let the LLM write only the new value; that is where the span becomes saved generation rather than a rewritten edit.
2. **Return-visit A/B** (`bench/tasks/return_*.yaml`): no cache against the cache. Measure pass rate, wall time, LLM-generated tokens, steps, and offered/taken/refused. The p9b/p10 scripted probe is the template.
3. **First-visit hint.** Give the system prompt the project type from the file list (Python/Go/Node/Rust) and the likely test command; the first turn is where the cache cannot help yet.
4. **d1 curation of learning.** The code now drops stuck turns; a turn-end d1 judgement ("did this output help?") could keep useful calls and prune the rest.
5. **Tune from the measurements:** the deadline, candidate count, the 0.6 policy floor, the 0.3/0.8 offer thresholds, and the routine count.

## Deferred, only if the measurements call for it

- **Stream catching.** While the LLM streams a call, match its partial arguments against pending offers. Once a long offer is matched, abort the stream and substitute the offer. First, research llama-server's abort and prefix-cache behaviour.
- **Intent categories** (a d1-placed category tree over templates). Code narrowing already brings d1 down to about 15 options, so this isn't needed yet.

## Where to look

- `docs/JOURNAL.md`: every experiment, with its numbers and findings, in order.
- `make run`: try it (chat TUI, LLM via llama-server).
- `DBOX_WASM=$PWD/dist/smolbox.wasm go test ./...`: the tests.
- `dbox seed corpus/*.db` and `dbox cache eval [-warm]`: build the seed, and measure offline.
