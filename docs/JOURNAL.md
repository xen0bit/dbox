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
