# dbox journal

One entry per experiment: hypothesis, change, result, verdict. Newest last.
Boards: `dbox eval board`. Runs live in runs/ (git-ignored).

## 2026-12-01 — first loop (b01)
- Hypothesis: d1 can route + compose commands from hand-written snippets; LFM3 only on low confidence.
- First live run: fill copied from meta fields (`now_writing`), spans ran across JSON, LFM3 emitted
  `<think>`/`<tool_call>` noise under "reply with the command only".
- Fixes: fill state = copyable sources only (fill v02); hole validation (length, single line);
  LFM3 prompted in its *native tool-call format* with a prefilled `<tool_call>…<parameter=command>`
  (clean single-line commands, ~100 ms).
- b01: decision-only 10/21, melded 16/21. Edits failed: line-number reads never worked.

## 2026-12-01 — E1 locate microbench (`dbox exp locate`, 20 cases incl. 540-line file)
| mode | exact | AUROC | ms |
|---|---|---|---|
| A text span → line | 6/20 | 0.54 | 104 |
| B number read | 0/20 | – | 122 |
| B number estimate (range grid) | 14/20 | 0.92 | 122 |
| D choice over lines (≤250) | 14/16 | 1.00 | 27 |
| C chunk8 × line (chunk × multiplier + remainder) | 17/20 | 1.00 | 106 |
- Verdict: d1 points by *choosing among shown options*, not by reading positions. The
  chunk/multiplier/remainder decomposition is the best general addresser; its confidence
  perfectly separates right/wrong → ideal handoff gate (wrong mean 0.37, right 0.86).
- Edits rebuilt: locate (D ≤120 lines else C), `old` copied from the located line only.
- b03: melded 19/21, decision-only 11/21 (5 s of decision time for all 21 tasks).

## 2026-12-01 — step back
- What d1 is good at: choices over shown options, nouls, short spans from small states.
  Bad at: spans from big noisy states, numbers, anything open-ended.
- Bottleneck: the hand-written snippet library. 20/43 handoffs in b03 were "LLM wrote a
  command no snippet fits". Decision share by chars is 0.32 (LLM prose replies dominate).
- Overfitting risk: one fixture, 21 tasks, templates tuned on them. Need a held-out split.
- Next: self-growing snippet store — induce templates from successful LLM-written text
  (copied substrings → holes), LLM writes `when`/asks, admitted only if d1 round-trips
  the original text from the new template. Store is a graph: hierarchical pick as it grows.

## 2026-12-01 — held-out reality check (h03)
- New fixture `toolkit` (shell scripts, ini, json; tasks phrased differently), tagged `heldout`:
  look at aggregates only, never tune on it.
- melded 10/12, **decision-only 1/12** (train: 11/21). 29 of 42 handoffs were LLM-written
  commands. The hand-written snippet library overfit the Python fixture: on a new project the
  decision model contributes routing and verification, almost no text.
- Verdict: the store must grow from use. Building induction with a round-trip gate.

## 2026-12-01 — self-growing store (g1–g5)
- Learned snippets: induce holes from LLM text that worked (pieces found in task/output/file
  list), anti-unify same-shaped snippets, LLM (describe) writes `when` + hole questions,
  admit only on a decision-model round trip. Store per run (`--grow`, `--store RUN`), chat
  store in ~/.local/share/dbox/store.
- Abstract `when` criteria lose to hand-written catch-alls in pick (candidate 0.02–0.35).
  Replaced by **recall**: a choice over earlier example requests (+none), and **choose**
  holes (file/dir as a choice over the list, not a span). Admission rose 1 → 7 of 22.
- Transfer A→B (same project, new questions): learned snippets used in 1–2 steps; decision-only
  stayed 0/10. Verdict: the store memorises, it does not yet generalise. Parked, not deleted.
- Ranked alternatives (try next-best snippets when the pick cannot be filled): no change.

## 2026-12-01 — bug: d1 SIGSEGV under the eval runner (vendored from pwrq)
- ORT out-params were `uintptr(unsafe.Pointer(&local))` through purego.SyscallN (a plain Go
  func): stack growth can move the local before the C call, C writes the stale copy, the local
  stays 0, next call dereferences null. Path-dependent (crashed only with an empty store).
  Fix: `escape(&local)` forces heap (verified with -gcflags=-m). Also fixed a smaller race:
  the ctx watcher could RunOptionsSetTerminate freed run options. Same code exists in pwrq.

## 2026-12-02 — E2: bigger LLM or bigger decision model? (oracle ablation, held-out 22 tasks)
Models unchanged; Claude (this session) stands in as the LLM via written-ahead oracle text
(bench/oracle/claude_heldout.yaml: commands + edit lines, no replies).
| condition | pass | decision share | LLM calls |
|---|---|---|---|
| d1 only | 2/22 | 1.00 | 0 |
| d1 + LFM3 (all roles, incl. replies) | 18/22 | ~0.29 | ~66 |
| d1 + LFM3 propose/block, d1 replies | 15/22 | 0.42 | 50 |
| d1 + Claude propose/block, d1 replies | 17/22 | 0.67 | 23 oracle |
- Claude vs LFM3 in the same roles: +2 tasks (n=22, not significant); LFM3 needs 2x the calls.
- With perfect plans, failures are decision-side: span copies of **whole short fields**.
  Measured over all traces (gold present): copy plan-as-command 11% (n=93), answer from
  short output 33% (n=24), answer inside longer output 80% (n=44).
- E3: the same whole-field judgement as a noul: AUROC 0.95 (positives P(yes)≈0.25, negatives
  0.04; threshold 0.10, fitted in-sample). Capacity is there; the span read hides it.
- whole_field node (asked when a span read is not ok):
| condition | before | after |
|---|---|---|
| d1 only, held-out | 2/22 | 5/22 |
| Claude plans | 17/22 (0.67) | 18/22 (share 0.85) |
| LFM3 plans | 15/22 (0.42) | 15/22 (share 0.61) |
| d1 only, train | 10/21 | 10/21 |
- Claude vs LFM3 after: fixed 4, broke 1 (sign test p≈0.38). Remaining Claude-oracle
  failures: 1 answer copy, 2 edit pipeline (locate/apply), 1 needs real generation
  (list two sections) - harness/decision side, not plan quality.
- Verdict: neither swap is justified by this data. LFM3's plans are nearly as usable as
  Claude's; the decision model's errors are formulation/calibration (fixable: E3), not
  capacity. Revisit a bigger LLM if harder multi-step tasks show a plan-quality gap.

## 2026-12-02 — M1: bigger decision models in the flow (decision-only, held-out 22)
New backends: `--decide d1|d1-enum|URL|split:URL`. llama.cpp's /v1/systemone serves
choice/noul/score only, so `decide.Enum` rewrites span reads as two choices (line, then
piece of line, with a "none" option for found). `split:` = server for choices, d1-2B spans.
| decision model | pass |
|---|---|
| d1-2B native spans | 5/22 (rerun of e3, identical) |
| d1-2B, spans as choices | 2/22 |
| d1-3B (llama-server), spans as choices | 0/22 (copies whole task lines as commands) |
| d1-3B choices + d1-2B spans | 4/22 |
Verdict: in this flow a bigger decision model buys nothing; span->choice emulation costs.
Fixed along the way: the guest deadlocked on `tar c | tar x` for the toolkit tree
(emulator pipe bug); workspace setup now goes through /dev/shm.

## 2026-12-02 — the LLM-alone baseline (should have been run on day 1)
`--arch pool` = LFM3's own loop (llm/act: tool call = move, text = answer).
| | train 21 | held-out 22 |
|---|---|---|
| melded flow, LFM3 (b03/h03) | 19 | 18 |
| LFM3 k=4, d1 picks move+reply (p1) | 14 | – |
| LFM3 forced to 10 steps then reply (p1 greedy) | 19 | 20 |
| **LFM3 alone, self-stop (L0)** | **20** | **21** |
LFM3 alone ~5 s/task, ~3.4 LLM calls/task. The old suites are saturated for a native
tool-calling 1.7B model; they cannot rank architectures. The melded flow's real offer was
cost (decision share), and even wall time is not better.
New hard held-out batch C (`heldout3`, fixture `ledger`: multi-hop settings, CSV sums,
running the program, a real failing test, multi-file rename, 400-line table with decoy).
| LLM alone on heldout3 | pass |
|---|---|
| LFM3-1.7B (native tool format) | 13/20 |
| Gemma-4-E4B (plain RUN/ANSWER format, server template) | 7/20 (bad awk trusted, invented numbers) |
Caveat: Gemma did not get its native tool-call format.

## 2026-12-02 — pool: which decision-model role helps the LLM? (heldout3, 20 hard tasks)
LFM3 runs its own loop; one decision is handed to the decision model.
| condition | runs | pass |
|---|---|---|
| LFM3 greedy (L0) | 1 | 13 |
| LFM3 k=4, majority vote (no decision model) | 2 | 13, 12 |
| **LFM3 k=4, d1-2B picks the command (pool_next)** | 3 seeds | **17, 17, 16** |
| same, d1-3B picks (llama-server) | 1 | 17 |
| same, Clef-Flash 9B picks (llama-server) | 1 | 17 |
| LFM3 k=4 vote, d1-2B picks the reply among answers + output lines | 1 | 14 |
| LFM3 greedy, d1-2B may stop early (pool_stop > 0.5) | 1 | 11 |
| LFM3 greedy, d1-2B critic sends unsupported answers back (pool_check) | 1 | 13 |
| d1-2B picks + critic | 1 | 17 |
| Gemma-4-E4B native tool calls alone | 1 | 11 |
| Gemma native k=4, d1-2B picks | 1 | 11 |
- d1 picking vs greedy, paired over 3 seeds: fixed 12 task-runs, broke 1 (sign p≈0.003).
  Vote over the same samples does nothing: the gain is the decision model's selection.
- Picker size does not matter (2B = 3B = 9B): the limit is now the candidate pool.
- On old held-out A+B, d1 picks: 22/22 (LFM3 alone 21/22).
- Roles that hurt or do nothing: stopping (early stops on edits), critic, reply pick.
- The bigger LLM (Gemma E4B) is a worse agent here than LFM3 1.7B in both formats.
| LFM3 k=8, d1-2B picks | 1 | 17 |
| LFM3 k=4 + Gemma native k=4, d1-2B picks | 1 | 9 (confound: stop = either model's greedy answer, so Gemma's early guesses end turns) |
| LFM3 k=4 + Gemma native k=4, vote (stop = majority) | 1 | 16 |
| train, LFM3 k=4, d1-2B picks | 1 | 20/21 (= LFM3 alone) |
- What works: **LLM proposes K, the decision model picks** (pool --k 4 --select decide).
  Next: diversify the pool (prompt variants), fix the mixed-model stop rule, measure pool
  coverage (is a right command among the K?), cost (4x LLM decode) vs a bigger LLM.

## 2026-12-02 — bug: pool cut LLM commands to their first line
`oneLine()` in the pool's parse truncated every multi-line command (heredocs,
`python3 -c "..."`), so multi-line edits never ran. Runs before the fix under-count
edits; heldout3 rerun below. Long candidates now show head + tail to the picker and
colliding keys are made unique (previously dropped).
| heldout3 (after fix) | pass | vs LFM3 alone |
|---|---|---|
| LFM3 alone | 14 | |
| LFM3 k=4 vote | 15 | fixed 2, broke 1 |
| LFM3 k=4, d1-2B picks | 17 | fixed 3, broke 0 |

## 2026-12-02 — heldout4 (fixture tasker, 20 harder tasks)
Edits checked by hidden asserts (each check verified: fails on the fixture, passes on a
reference fix), 1500-line log analysis, dev/prod traps, a 2-turn edit.
| condition | pass | edit (7) | notes |
|---|---|---|---|
| LFM3 alone | 7 | 0 | |
| LFM3 k=4 vote | 8 | 0 | vs alone: fixed 1, broke 0 |
| LFM3 k=4, d1-2B picks (2 seeds) | 8, 8 | 1, 2 | vs alone: fixed 5/4, broke 4/3 (churn, no net gain) |
| Gemma-4-E4B native alone | 5 | 0 | |
| snippet flow + LFM3 | 2 | 0 | |
- The suite splits: every setup is at 25-40%, so there is room to push.
- Edits are the wall: multi-line code changes through `run_command` (sed/heredoc/python)
  are beyond LFM3 1.7B; the picker cannot pick a working edit that was never sampled.
- d1 picking helps on heldout3 but churns on heldout4 (wins on compute/edits, loses on
  multihop). Next levers: an edit tool (str_replace) instead of shell edits; execution
  feedback for edit candidates (run tests, pick by result); more diverse proposers.

## 2026-12-02 — edit tool + probe-verified edit selection
- act v02: `edit_file(path, old, new)` (exact replace, whole-file write when old is empty,
  trailing-whitespace tolerant); invented tools (read_file, grep, list_dir) shimmed to shell.
- `--probe`: each edit candidate is applied, checked (py_compile + the turn's last test run,
  else `python3 -m unittest discover -s tests`), undone; the picker sees the check result.
| heldout4 | pass | edit/7 | read/13 | vs LFM3 alone | s/task |
|---|---|---|---|---|---|
| LFM3 alone | 7 | 0 | 7 | | 13 |
| k=4, d1 picks (2 seeds) | 8, 8 | 1, 2 | 7, 6 | +5-4, +4-3 | 21-26 |
| edit tool, alone | 6* | 3 | 3 | +3-4 | 16 |
| edit tool, k=4, d1 picks | 8 | 2 | 6 | +4-3 | 19 |
| **edit tool, k=4, probe, d1 picks (2 seeds)** | **9, 11** | **3, 4** | 6, 7 | **+5-3, +7-3** | 36-38 |
\* one task crashed: d1 OOM on a reply choice over a long transcript (now capped).
heldout3: all edit-tool variants 14-16 (d1 picks without the tool: 17) — near ceiling.
- The edit tool unlocks edits but the v02 prompt costs reads (alone: 7 -> 3).
- Next: prompt library (v01 + v02 sampled together, d1 picks, probe on).

## 2026-12-02 — pool dev rounds D0-D12 (negative results), then a redesign
- Dev suite: 6 edit tasks on pyproj (`bench/tasks/dev_pyproj.yaml`). Pool with d1 picking
  among k LLM samples: 4/6 at ~35 LLM calls/task (D5, trial + assert). Vote / greedy: 3/6.
  Clef 9B as picker: 4/6, 2x slower. Generic d1 gates (final, done, reveal, lead): 1-4/6;
  none moved the result.
- Two corrections from review: generic, broad d1 questions do not help (known); and
  trial/probe execution of candidates is speculative execution that does not fit a real
  host (the sandbox is containment only). Pool work stops here.
- Redesign: `docs/DESIGN-library.md`. A per-project library of procedures (decision
  graphs) that an LLM authors from its own successful runs; d1 walks them for later
  requests of the same kind and hands off to the LLM when unsure. Tools: read, write, run.

## 2026-12-02 — episodic benchmark + 3-tool loop baselines
- `bench/fixtures/webapp` + `bench/tasks/families_webapp.yaml`: 4 families x 4 variants
  (config lookup, deploy-log lookup, config change, version bump). The library persists
  across a run; reported per family as first variant vs later variants.
- Loop baselines (read/write/run, 12 steps):
| run | pass | LLM calls | lookup | log | change | version |
|---|---|---|---|---|---|---|
| LFM3 1.7B | 6/16 | 90 | 3 | 0 | 3 | 0 |
| Gemma-4-E4B | 7/16 | 31 | 4 | 0 | 3 | 0 |
| Ternary-Bonsai-2-27B Q2_0 | **12/16** | 44 | 4 | 4 | 4 | 0 |
- Bench bugs fixed on the way: a too-strict answer regex, an ambiguous log prompt, and a
  read tool that clipped the head of files (it now keeps the head and says how to see more).
- version-bump: every model edits pyproject.toml and misses app/__init__.py.

## 2026-12-02 — library with Gemma as author (A1, A2)
- A1: 7/16, 71 LLM calls, 0 tasks served by d1. One procedure admitted, scoped too narrowly
  ("database pool size"), so its own entry gate correctly rejected the other lookups.
- A2 adds extend-on-near-miss (recall's best procedure, rejected by its gate, is rewritten
  into its next version covering both): same 7/16, 71 calls. Gemma's rewrites go the right
  way but never pass replay in 4 attempts (copy-from-text spans d1 cannot read, lines_of
  misuse, YAML slips).
- What works: lint and replay feedback reach the author; replay caught a wrong loop answer;
  per-procedure entry gates separate request kinds (0.91 vs 0.03). The limit is the author.
- Bonsai-27B (Q2_0, stock llama.cpp >= b11556, ~8.5 GB, 60 tok/s, thinking off) is the
  stronger author stand-in. First B1 attempt was invalid: my YAML repair did not handle a
  shell command's quotes inside a single-quoted scalar (fixed, tested on its output).
- Held-out: `bench/tasks/families_tasker.yaml` (tag tfam), 4 families on the tasker fixture
  (TOML lookup, run-log, TOML change, JSON job lookup); written before any tuning on it.

## 2026-12-02 — library with Bonsai-27B as author (T1, T2, B2; old code)
| run | suite | pass | LLM calls | served by d1 (0 calls) | calls per family (variants 1-4) |
|---|---|---|---|---|---|
| T0 loop | tasker | 16/16 | 41 | 0 | lookup 2,2,2,2 · log 4,3,4,2 · change 3,3,3,3 · job 2,2,2,2 |
| T1 lib v2 | tasker | 16/16 | 62 | 3 | lookup 5,**0,0,0** · log 12,3,4,6 · change 7,3,3,7 · job 2,2,2,6 |
| T2 lib v3 | tasker | 16/16 | 102 | 4 | lookup 7,**0,0,0** · log 9,5,0,7 · change 7,10,11,7 · job 10,13,10,6 |
| B2 lib v3 | webapp | 12/16 | 125 | 0 | lookup 6,7,6,6 · log 7,7,7,5 · change 11×4 · version 7,7,7,9 |
- The mechanism works where authoring succeeds: toml-lookup's later variants took 0 LLM
  calls (~1.5 s against 13-25 s for the loop).
- The cost problem: when authoring fails, every later variant pays for it again (~10 calls
  each), so the library run costs 2-3x the loop alone.
- Most repeated authoring failures traced back to the harness, not the model: three tool
  implementations that disagreed (loop, walk, replay), a hand-rolled YAML DSL with shell
  commands inside quoted scalars, feedback that hid the real fault (tracebacks cut to their
  head, "no options" without the command's stderr), and dead architectures in the code
  paths. The CLI did not use the library at all.

## 2026-12-02 — refactor (branch refactor/tools-core)
- `internal/tools`: one read/write/run implementation (Go-side line numbers, head+tail
  clipping, exit codes, loose-match edits with a unified diff), used by the LLM loop, d1's
  walk and replay alike.
- `internal/agent` rewritten (pool, grow, oracle, flows, tmpl and snippet templates
  deleted; all in git history): library -> d1 walk -> LLM loop -> learn.
  Replay walks a candidate procedure on the project as it was before the turn (sandbox
  snapshot/restore), compares what it wrote with the LLM's change, then restores the
  post-turn state; a test checks that replays leave no trace.
- Authoring is JSON constrained by a schema (llama-server `response_format`): one branch
  per node kind, with `kind` first and every field that kind needs required (the grammar fixes
  property order, so optional fields got skipped past for good: "choice without options" x3),
  string lengths capped (a command repeating `-g` globs ran to the token limit; the server
  enforces maxLength, checked), ids restricted to what `{holes}` can name.
- Feedback fixes found by a 3-task smoke run: gates see only the request (the author wrote
  gates about the project: P=0.48); an empty choice says which command printed nothing and
  its stderr; cut-off JSON is reported as cut off; retries sample at 0.7.
- Authoring budget: after f failed authorings of a kind (matched by d1), the next 2^(f-1)
  requests of it are done without learning.
- `dbox chat` now uses the library: per project under the data dir, seeded from
  templates/library, `--llm-url` for any OpenAI-compatible endpoint, `/library`, `/why`.
- Thinking check: llama-server thinks by default with this template unless
  `enable_thinking: false` is sent; the client always sends it, so earlier "thinking off"
  runs are valid.

## 2026-12-02 — N1-T (new agent, held-out tasker, author thinking off)
- 13/16, 39 LLM calls (T2 old code: 16/16, 102; T0 loop alone: 16/16, 41). The budget cut
  later toml-lookup variants from 5 calls to 2.
- The 3 failures were d1 serving wrong answers with 0 LLM calls: a "when did X last fail"
  procedure whose gate let in "last succeed" (P=0.89), "whatever its result" (0.92) and
  "how often does X run" (0.76), helped by served requests being appended to the examples.
  Fixes: the author writes near misses, and d1 must reject each one at the gates before
  the procedure is kept; served requests are no longer added to the examples.
- Filter bugs found in traces: `grep -n` on one file ("1499:text") was not stripped; a
  "12:30:00" line read as path 12, line 30; an ISO line "2026-11-17T20:04:24 ..." read as
  path "2026-11-17T20", line 04 (field1 gave "24"; this tainted N1-Tthink, moved to _invalid).
- Budget kind matching: one choice over earlier requests (threshold 0.5) missed same-kind
  lookups; now one noul per earlier kind with concrete criteria (probe: same kind 0.92-0.98,
  other kinds 0.00-0.52).

## 2026-12-02 — N2 runs (new agent + near misses, timestamp filter fix) and V1
| run | suite | pass | LLM calls | d1 calls | served by d1 (right) |
|---|---|---|---|---|---|
| T0 loop | tasker | 16/16 | 41 | 0 | 0 |
| T2 lib, old code | tasker | 16/16 | 102 | — | 4 |
| N1-T | tasker | 13/16 | 39 | — | 4 (1) |
| **N2-T** | tasker | **15/16** | **49** | 141 | 2 (1) |
| N2-Tthink (author thinking medium) | tasker | 14/16 | 51 | 168 | 4 (2) |
| B2 lib, old code | webapp | 12/16 | 125 | — | 0 |
| **N2-B** | webapp | **12/16** | **65** | 175 | 3 (2) |
| V1 loop, thinking medium | version-bump only | 2/4 | 20 | 0 | 0 |
- Cost: the new agent costs about what the loop alone costs (49 vs 41 on tasker), against 2-3x for
  the old code (102, 125). The authoring budget makes later variants of a kind take 2-3 calls.
- Every failure in N2-T/N2-Tthink and two of N2-B's four are wrong answers served by d1 with
  no LLM call. Near misses help but only cover what the author thinks of ("how often does X
  run" and "last run, whatever its result" got through), and a learned write template lost
  TOML quotes (`timeout = 30m`) because every variant the author tried was an integer.
- Author thinking (N2-Tthink) did not help: 14/16, slower authoring, same failure kinds.
- version-bump: N2-B 0/4 (the LLM changes pyproject.toml only; d1 then repeats that on f-ver-3).
  With loop thinking (V1) Bonsai changes both files on f-ver-1 and f-ver-2, then not on 3 and 4:
  2/4 against 0/4 without thinking.
- Next: after a d1 write, check that the file still parses (TOML/JSON/YAML/Python) and hand
  off if not; served answers need a cheap check as well, since a wrong serve is the most
  costly failure.

## 2026-12-02 — return visit (R1): same suites, starting from the learned library
| | pass | LLM calls | d1 calls | served by d1 (right) | wall |
|---|---|---|---|---|---|
| N2-T first visit | 15/16 | 49 | 141 | 2 (1) | 238 s |
| R1-T return visit | 15/16 | 28 | 58 | 4 (3) | 72 s |
| N2-B first visit | 12/16 | 65 | 175 | 3 (2) | 416 s |
| R1-B return visit | 12/16 | 29 | 57 | 6 (3) | 115 s |
- 3.3-3.6x faster, half the LLM calls, same pass rate. Most of the gain is not d1 serving:
  the inherited authoring budget skips failed authoring, so the LLM does those tasks in 2-3
  calls. d1 served 10 tasks alone, 6 right: wrong ones are first-visit mistakes repeated fast
  (t-log-2; a version-bump procedure learned from the LLM's one-file bump, served 3x).
- Identical requests are the best case for recall; a realistic return visit needs new
  wordings and values.
- Next: procedures serve alone only after k LLM-checked agreements (shadow mode, one judge
  call), with disagreements demoting them and becoming near misses; parse check and
  "old value still present elsewhere" check after d1 writes.

## 2026-12-02 — PAUSED: trust/shadow-check runs (B13), resume tomorrow morning
Built (uncommitted, tests pass): `--trust N --spot M`. A procedure's result is
checked by the LLM (read-only tools, ≤4 steps, `internal/agent/verify.go`) until N
checks in a row came back right; after that d1 serves alone, and every Mth result
is checked anyway. When a check finds a result wrong, the result is undone, the LLM
does the request with the check's finding, and learning repairs the procedure (new
version, so trust resets). New return-visit suites with new wordings and values plus
two kinds of request not seen before: `bench/tasks/return_tasker.yaml` (tag `tret`,
14 tasks), `return_webapp.yaml` (`fret`, 13). Their edit checks were validated against
the untouched and the correctly edited fixture.
Queue `runs/_logs/b13.sh` (binary `bin/dbox-n3`, Bonsai on :9944): RT0, RB0 (return
visit, no checks), FT3→RT3 and FB3→RB3 (first visit then return visit, trust 3 spot 5).
Estimated at about 1.5 h in total; the first visits cost the most. Paused 3 tasks into RT0
(moved to `runs/_invalid/RT0-paused`). To resume: `bash runs/_logs/b13.sh`, plus the
*/4 review cron. A cheaper order, if time is short: RT0 and RB0 first (about 5 min each),
then FT3→RT3.

## 2026-12-02 — authoring budget skipped learning from nearly everything (fixed)
Seen in the chat (LFM3): after one failed authoring, every later LLM-handled request was
"skipped (budget)", silently. Two bugs: (1) a skip never saved the budget, so the skip count
stayed 0 and the "retry after 2^(f-1) skips" never came: a matched kind was skipped forever;
(2) the d1 match ("same kind of task as <earlier>?") said yes to unrelated chat questions
(0.8-0.95, e.g. "Do you have tool calls available?" vs "Is python available?" 0.95). New
question, both requests in the state: "Would the same steps answer both `request` and
`earlier_request`, with only a name or value changed?" Probe, 11 pairs: true pairs
0.51-0.91, others 0.04-0.29 (threshold 0.7; a miss only costs an attempt). Skips now show
in the chat. All N2/R1 runs used this budget: the skip-save bug may have cost them learning.
Note: all runs so far used --decide d1 = in-process d1-2B (not d1-3B as said earlier).

## 2026-12-03 — recall as the floor of learning: record the turn when authoring fails
With LFM3 in the chat, the LLM almost never writes a procedure that passes lint, so the
library learned nothing, not even exact repeats. Now, when authoring fails (or the budget
skips it), the turn is recorded without the LLM (`internal/agent/record.go`): the steps that
succeeded (failed commands dropped, writes kept with their edit), a gate that lets in the
same request in any wording and rejects other names/values/amounts, and a reply that puts
each step's fresh output where the LLM's reply quoted it. It passes the same replay as an
authored procedure; trust checks cover its first serves. Lint skips the authored-only rules
for author: recorded (3+ examples, 2+ nodes, request literals, literal braces). The budget
still counts the authoring failure, so the LLM does not retry authoring that kind at full
cost. Live (LFM3): fibonacci recorded, reworded request served by d1 + check (1/3), primes
request rejected by that gate (0.03) and recorded on its own.

## 2026-12-03 — new direction: the LLM drives, d1 is a tool-call cache
d1 serving requests alone (with trust checks) was less effective than hoped. Now the LLM
always drives a normal chat with opencode-style tools (bash, read, edit, write; bash is real
bash in the sandbox: vm image rebuilt, smolagentd built on the host, `.dockerignore` keeps the
corpus out of the build context). d1 offers the next tool calls from a SQLite library as a
`<fast_decisions>` block; the LLM takes one with `decision(id)` or `decision(id, old, new)`.
The procedure system (internal/lib, authoring, budget, record, replay, verify, trust) is
removed. The B13 trust runs (paused entry above) are moot.

Library (`internal/cache`): calls are generalized into templates (programs, subcommands,
flags and operators literal; values become typed holes ⟨path⟩ ⟨arg⟩ ⟨str⟩ ⟨num⟩ ⟨url⟩
⟨hash⟩ ⟨script⟩), with a family (git diff, python3 -m pytest, read .go), transition counts
(edge), bash descriptions (note) and requests→first call (FTS5). Seed from the opencode
corpus (`dbox seed corpus/*.db`, 1m52s): 24,875 sessions (one in ten held out), 642k calls →
93k templates, 15k kept (seen 2+), 22 MB at ~/.cache/dbox/seed.db. The seed keeps no concrete
arguments; a project library keeps its own calls (instance).

Offline eval (`dbox cache eval`, held-out sessions replayed, each project's library learning
as it goes; code narrows, d1 ranks):
- v1 (security agents), 200 sessions, 4,010 bash/read calls: template among 12 candidates
  79.8%; exact call among the concrete calls 12.8% (one value off 57.5%); 3.7 ms code/step.
  read 22% exact; rg searches 0.9% (the pattern is new each time); repeated commands high
  (secstate validate 88%, go build 46%).
- v2 (general), 200 sessions, 24,397 calls: template 48%, exact 4.1%; python3 heredoc
  scripts are a third of all calls (0.5%); read 97.5% template / 12.5% exact.
- d1 ranking (v1, 60 sessions, 300 steps, 14.6 options): 68 ms per step; top3 16.3% of calls
  (the concrete ceiling was 18.9%: d1 puts 86% of reachable hits in its top 3); top1 only 3%.
  The bundled "is any option next?" noul is useless (passes 98%): gating will come from the
  per-template taken/shown counts learned live.
So the cache serves the repetitive part of the work (repeated commands, reads of files named
in outputs) at ~75 ms per step, far inside an LLM step; exploratory searches and one-off
scripts stay with the LLM. Intent categories (plan phase 3) are deferred: code narrowing
already brings d1 to ~15 options.

First live runs (LFM3, plain chat on the pyproj fixture, 5 requests: run the tests ×3, show
parser, list src/inventory; fresh project library over the seed). Run 1 showed junk fills (a
file after `cd`, paths in rg pattern holes); fixed (holes take only values of their own type,
a value fills one hole, `cd` takes directories, diff a/ b/ prefixes stripped). Run 2: offers
were sensible by the last turn (`python -m unittest discover -s tests -v` offered as #20, top
pick, 0.92), but LFM3 never called `decision`: it wrote the offered call out itself (counted
as taken). So with a 1.7B LLM the cache saves no generation yet; whether a bigger LLM (Bonsai)
uses `decision`, or whether the offer needs to be phrased differently, is the next question.

Why LFM3 ignores `decision`: a one-step probe (`internal/agent/probe_decision_test.go`,
DBOX_PROBE=1; 6 states where offer 1 is the right next call, 2 where none fits; 4 seeds,
temperature 0.7). Offer taken with decision / written out by hand, of 24:
- current prompt 0/20; stronger system prompt 0/19; hint under the block 0/19; stronger tool
  description listed first 0/20; all of these 0/20; a text example in the system prompt 0/20.
- decision as the only tool: 19 taken (reads the block fine; 6/8 misuse when none fits).
- a fixed example exchange (two earlier turns that took offers) at the start of the
  conversation: 3/13; with the stronger tool too: 5/11, none misused. Mostly at turn start;
  after a tool result it still writes the call. Side effect: more tool calls on a pure chat
  question.
So the tool works mechanically, but LFM3's trained preference for bash/read beats wording.

## 2026-12-03 — offers only where they save output (no reads; status commands, edits)
Reads are cheap for the LLM to write and their output cannot be cached, so they are no
longer offered. Offers are now bash commands (from the template graph) plus:
- **edits** from this project's earlier edits, offered only when they apply to the file as it
  is now (code reads the file host-side, no VM): its oldString present → the same edit
  again; its newString present → a revision, offered with the new text unchanged, which
  `decision(id, old, new)` changes (for an edit the change applies to the new text, else to
  the file name). `internal/cache/edits.go`; agent test revises `pool_size = 50` to 75.
- **recall**: this project's earlier commands whose values the moment names (an id, file or
  symbol in the request, the last output or the last calls), wherever they sit in the graph.

`dbox cache eval -warm` now lets each project's earlier sessions (ids are time-ordered)
teach its library before a held-out session is scored, as for a returning user; and reports
the ceiling, the share of bash calls made before in the same project.
- v1, 200 sessions, 2,000 bash calls: made before 18.2% (cold, held-out sessions only:
  6.7%); exact among offered candidates 4.4% → 7.1% with recall 8. Most remaining repeats
  are searches (opencode grep/glob as rg). Status commands were already caught
  (secstate validate 88%, go build 46%), but are a small share of the corpus's bash.
- v2, 100 sessions, 12,515 bash calls (cold): made before 0.6%. v2's bash is one-off
  python scripts, `export …`, `kill <pid>`: nothing to cache.
- d1 over the merged list (v1 warm, 100 sessions, 400 steps, 21 options): top1 3% → 11%,
  top3 13%, 82 ms per step.

LFM3 probe with the new offer kinds (bash status commands, edit re-apply/revise): still 0/24
taken with decision under the current prompt (2/24 with the example exchange). It writes
the offered call out (11/24), merges several offers into one command (`git status && git
log … && ls -la`), and writes the revised edit itself (3/4 correct). Scoping changes what is
worth offering, not how LFM3 responds to an offer.

## 2026-12-03 — forced decision starts and history rewriting (LFM3 takes offers)
Two ways to get a small LLM to take offers, both keeping the prompt cache:
- **Forced start** (`Config.Force`, chat `--force 0.5`): when d1 gives an offer at least that
  probability, the step's reply is started as a decision call (llama-server
  `continue_final_message`; the call's opening and closing text are read from the model's own
  template through /apply-template, `llm.Client.CallPrefix`), stopped at the call's end. The
  LLM only writes the number (7 tokens), or 0 to pass, and then the free step runs. The prompt
  is unchanged, so both requests hit the cache.
- **History rewrite**: a call the LLM writes that an offer of this turn makes (as offered, or
  with one span changed: a value in a command, an edit's new text) is kept in the history as
  that decision call, as if the LLM had made it. Plus a fixed example exchange after the
  system prompt (`Config.Examples`, offers taken as-is, with a change, and passed with 0).

Probe (8 states, 4 seeds; right offer taken of 24 / misused when none fits of 8):
current 0/0; examples alone 1/0; forced 6/2; forced + examples 11/2 (the probe forces every
state; the agent forces only when d1's top offer is likely).

Live (LFM3, pyproj, 7 requests incl. MAX_ITEMS 200 → 300 → 100):
- First run: forcing looped (the same rg and an unchanged revision taken ~16 times). Fixed:
  a call made this turn is not offered again unless a file changed since; a revision taken
  unchanged counts as a pass. Edits revised against an offer that had dropped out of the
  latest block were missed: decision and the rewrite now take any offer of the turn
  (numbers are unique).
- Final run: 11 of 17 tool calls were decisions (8 bash, 3 edits: both MAX_ITEMS revisions
  kept as `decision(id, "200", "300")` and `(id, "300", "100")`); 6 forced takes at 7 tokens
  each, 5 rewrites (the LLM wrote those in full; their value is the example they leave); 6
  forced passes cost 42 tokens in all.

## 2026-12-03 — the user's `make run`: forcing made it awful; fixed by reviewing traces call by call
The user's session (empty scratch folder; "What does your system prompt say?", "Hello!",
"list the folders in the root /", "ls -la /"): forced `ls -R`/`ls` on chat messages, a
failing `rg --files -g /` taken ~20 times until esc, offers like `rg -n
--break-system-packages`, and the junk learned (`ls -R` ×9, "Hello!" → `ls -R`). My uptake
numbers had hidden all of it. Causes and fixes:
- The force gate was d1's top choice probability: 1.0 whenever there is one option. Now each
  offer gets a d1 relevance noul ("Is this tool call a step toward what the user asks for in
  `request`?", the call named in the question; a revision offer is asked as "change X to a new
  value"); shown at ≥0.3, forced at ≥0.8. Probe: 23/27 right side of 0.5 (greetings, questions
  about the assistant 0.01-0.08; revisions 0.92-0.96; held-out 6/6). Weak: which directory
  (`ls -R` for "root /" 0.97) and calls already made (code handles those).
- Code check for forcing: if the request names a path, file, quoted string or identifier, the
  forced offer must contain one (`ls -la` is never forced for "ls -la /"; shown, the LLM can
  change it).
- Failed calls (and "command not found" behind a pipe) are never offered again in the turn;
  no forcing right after a failed step; forced takes are neither learned nor counted taken.
- Offers are only calls this project made (and its edits); seed templates rank them but no
  longer generate calls from context values (a guessed `mkdir -p 'ls -R'` had been taken and
  created a folder). `cache eval -guess` keeps the old behaviour for offline comparison.
- The rewrite never turns a call the LLM already made this turn into a decision (it made
  LFM3's own `ls -R` loop look chosen); a third identical call gets a one-line note.
Replays reviewed call by call: no offers on chat turns, no loops, no junk; the MAX_ITEMS
revisions kept as decision(id, "200", "300") / ("300", "100") and the file ends right. LFM3's
own errors remain (running `go test` in a Python project, listing the current folder for
"root", inventing its system prompt). Cost of the safety: forced takes rarely fire now (0 in
these replays); the cache mostly shows and rewrites, which saves no generation yet.

## 2026-12-03 — second user session (HTTP boilerplate): malformed calls, a forced background server
Trace 20261203-170631, end: LFM3 began a long call as prose ("Let me fix ... ```bash cat >
boilerplate.py << 'EOF' ...") and finished it in its tool-call markup (`</parameter>
<parameter=description>...</function></tool_call>`) without opening it; the server could not
parse it, so ~650 tokens of half-call became the turn's reply (turns 10 and 11). Now
recovered (`internal/agent/recover.go`): the unopened first argument is the fenced block, the
rest from the markup, the tool from the argument names; both real replies recover to the
full heredoc command.
The cache had also forced `cd / && python3 boilerplate.py 8000 &` twice (after the user had
said no backgrounding): a background command exits 0 even when the program fails at once,
so it had been learned as a success. Now: background (`… &`, nohup) and multi-line commands
are never learned or offered; forcing needs a routine call (succeeded 2+ times in the
project); an offer passed over 3 times in a turn is dropped for the turn.
LFM3 also looped 30+ times on the same background command (its own calls): the same call with
the same output a 4th time now ends the turn with a short note to the user.
Replays of turns 8–11 after these fixes (r3, r4):
- With background commands allowed, each `python3 main.py &` hung for the sandbox's 2-minute timeout, because the
  output pipe stays open. The bash tool now refuses them at once (`tools.Backgrounds`) and names `timeout N` as the
  way to try a server. LFM3 moved to `timeout 4 … ; echo "exit: $?"` on its own after a few refusals.
- The loop breaker keyed on the arguments, description included, so a reworded description slipped past it. It now
  keys on the command. In r4 it ended two turns ("stuck") instead of 40-step runs.
- The cache did amplify LFM3's own loops. `…; echo "exit: $?"` exits 0, so it was learned, then offered and taken
  again across turns with the same output ("exit: 124"). Now a call that gave the same output twice in the session is
  not offered again.
- Not fixed: LFM3 itself never wrote a working test for the kit (an empty folder at the end). That is model capability,
  not the cache.

## 2026-12-03 — OpenCode v2 prompt, offer scope, turn policy, edit spans

**Prompt and tools.** Replaced the one-paragraph system prompt with an adaptation of OpenCode v2's Build prompt
(cloned `sst/opencode`; `packages/core/src/session/runner/prompt/system.txt` plus the per-tool guidance in
`session/system-prompt.ts`). It states the Linux sandbox, `/work`, that every call really runs, one call per step,
that the project's own tests are the source of truth, and "do only what the request asks". The `bash` description now
states the sandbox, background refusal and `timeout N`. This fixed the first-turn `go test` in a Python project:
the no-cache pyproj run now reads the tree and uses `python -m unittest`/`pytest`.

**Flags for A/B.** `chat --no-cache` (LLM alone, no examples), `--seed`, and `--no-policy` (code classification only).

**Offer scope.** `cache.Offerable`: only status, build, test, lint and verification families are offered:
`git status/diff/log/show`, `go test/build/vet`, `pytest`/`unittest`/`py_compile`, `make`, `npm`/`yarn`/`pnpm`,
`cargo`, `ruff`/`mypy`/`eslint`/`tsc`, `secstate validate/sync`, container status. `ls`, `cat`, `rg`, `grep`, `find`,
`python3 -c`, `export`, `curl` and other exploration or one-off commands are not offered. The polluted scratch library
had offered `ls -R` at 0.97-0.99 and the model took it; after the whitelist the same session offered no `ls`/`rg` at all.

**Turn policy.** Code classifies each request as `answer`, `inspect`, `run` or `change`; an ambiguous request gets one
d1 choice over the four, with a 0.6 confidence floor (the live "Continue" scored `answer` 0.52 and correctly fell back
to the code default, `change`). `answer` is one LLM call with no tools and no decision model, so a greeting cannot
trigger an offer. `inspect`/`run` are read-only with a 12-step budget; `change` is the full loop.

**Read-only turns are not vetoed per call.** A read-only turn that tries to edit is stopped with a deterministic
report of the last real result, never an invitation to retry. The earlier per-call veto caused a 37-step, 201 s flail
on "run the tests and tell me which test fails" (p12). With the hard stop, the same turn stops in 4 steps and reports
the unittest failure (`test_count_items ... FAILED (failures=1)`). The model still tries to fix in some read-only turns
(p15/p17); the guard catches it, and the report is truthful because it is built from the tool output rather than a
model summary (a model summary after a blocked edit claimed the edit had been made).

**Edit spans.** `cache.Spans` offers the line of the file just read when the request names a number or quoted value
(code finds the candidate lines from the request's words; d1 chooses if there is more than one). The offer is
`oldString == newString`, so `decision(id, old, new)` changes only the value, and the template is created on demand
(`DB.EditTemplate`). Live: the `MAX_ITEMS = 100` line was offered at 0.98; the model wrote the edit and the history
rewrite kept it as `decision(8,"100","300")`; the edit applied. LFM3 still writes the full edit, so this does not save
generation yet — forced revisions are the next step.

**Learning.** A turn that ends `stuck` or `step_limit` is unlearned: the instance, template seen count and edge are
decremented or deleted (`DB.Unlearn`). `a.same` now clears when a call's output changes, instead of suppressing the
call for the rest of the session.

**Live A/B on pyproj, same prompt and seed.** p9b no cache: 31 LLM calls, 1,870 generated tokens, 26 steps, 103 s;
p9b over-fixed a test it was only asked to report. p10 cache + examples: 20 calls, 1,077 tokens, 15 steps, 61 s, same
final code, and it reported before fixing. p11 cache with `--no-examples`: 31 calls, 1,750 tokens, 26 steps, 85 s and
over-fixed; keep the fixed examples. p10's d1 cost was 32 calls / 1.7 s against 5.5 s of LLM time; the win was fewer
steps and calls, not shorter commands.

**Open.** Forced revisions (prefill the new value) to turn the span into saved tokens; a return-visit A/B that measures
pass, tokens, wall and refused/blocked steps; a first-visit project-type hint; the d1 policy is weak on "Continue"
(0.52); the model still prefixes `cd /work`. All tests pass (`DBOX_WASM=… go test ./...`).
