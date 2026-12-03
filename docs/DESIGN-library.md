# Design: a self-growing decision library

Status: proposal (2026-12-02). Replaces the pool loop as the main direction.

## The idea in one paragraph

A capable LLM (LFM3 locally today; eventually whatever large model the user
points dbox at) is the **author**. A fast decision model (d1) is the
**runner**. When the user asks for something the library cannot handle, the
LLM does the task once. Then it writes down how it decided each step as a
small decision graph made of **specific** questions about this user's
project. The next time the user asks for that kind of thing, d1 walks the
graph alone in milliseconds, with no LLM call. When d1 is unsure at a node,
that node alone goes back to the LLM, which patches the graph. The library is
seeded by hand and grown by the LLM. Its value is in the user's repeated
work, not in generalising to arbitrary tasks.

## Why this shape

- Decision models are strong on narrow questions over shown material ("which of
  these 3 config files is the dev one?", "does this line set the timeout?").
  They gain nothing from broad, generic questions ("is the work done?"). The
  pool gates showed it again: `pool_done` gave a correct diff and a subtly
  broken one the same 0.76.
- Specific questions cannot be written ahead of time for every project. They
  have to be written per project, per task family, by something that
  understands the task: the LLM.
- Real IDE use is repetitive per user: the same repo, the same kinds of
  request ("bump the version", "what's the timeout in prod", "add a route like
  /users", "why did the nightly job fail"). The LLM's cost is paid once per
  family; d1 runs every later occurrence.
- The earlier snippet store (g1–g5) learned *commands* and was judged on
  *transfer to unrelated questions*. It "memorised, did not generalise". For a
  per-user library, memorising the user's families is the point, so the earlier
  verdict came from the wrong evaluation.

## Units

**Procedure.** A decision graph for one task family in one project.

```yaml
procedure: config-value-lookup
version: v03            # bumped on every patch; old versions kept
project: <project fingerprint: repo root + remote>
examples:               # requests it has served; recall matches against these
  - "what's the retry base delay in dev?"
  - "what timeout does prod use?"
author: {llm: gemma-4-e4b, trace: runs/.../t12.jsonl}
stats: {uses: 14, ok: 13, handoffs: 1, last_used: 2026-12-02}
entry:                  # preconditions, also specific (cheap rejection of false recalls)
  - noul: "Does the request ask for the value of a setting, not to change it?"
nodes:
  env:
    choice: "Which environment does the request name?"
    options_from: {cmd: "ls config/*.toml", each_line: true}   # options are concrete files
  read:
    run: "cat -n {env}"                                         # deterministic, read-only
  key:
    choice: "Which line of {env} sets the value the request asks for?"
    options_from: {last_output: lines}
  answer:
    span: "The value on line {key}, with its unit"
    reply: "{answer} (from {env}:{key.line})"
```

**Node kinds:**
- *choice*: options come from a command, a file listing, or the last output.
  They are never free text.
- *noul*: a yes/no gate.
- *span*: a short read, used only over a single chosen line or block.
  d1 is good at that and bad at spans over large noisy state.
- *read* / *run*: a `read` or `run` call whose holes are filled by earlier
  nodes.
- *write*: an edit template, such as "replace the value on line {key} with
  {new}". Novel code still goes to the LLM, through an `llm:` leaf with a
  narrow prompt.
- *reply*: a template.
- *llm*: a leaf that is a deliberate, scoped LLM call.

Every question names concrete things: files, identifiers, the kind of line. A
question that would read the same in any project is a smell.

**Library.** A per-project store of procedures, plus a small hand-written
seed:
- the node-kind schema;
- a few generic procedures ("read file X", "run the tests", "show the diff"),
  so the LLM has examples to imitate;
- the recall node.

The library lives on disk as YAML, so the user can read it, edit it, or
delete entries. That matters on a real host: the user can see what the tool
will do without asking an LLM.

## Tools and context

The LLM's tool loop and the d1 procedure actions share the same three tools,
and nothing else:

| tool | does | on a host |
|---|---|---|
| `read(path, from?, to?)` | file contents with line numbers | free |
| `write(path, old, new)` / `write(path, content)` | edit a span or a whole file | shown as a diff, needs the user's approval |
| `run(command)` | shell command, output clipped | visible; read-only commands may auto-run |

Listing, grep and tests are all just `run`. No shims, no trial or probe, no
specialised tools: each one costs the small LLM accuracy and the d1 walk
speed, and none of them transfer to a host.

Context is per node, not per transcript. A node declares the inputs it reads
(the request, one earlier node's output, one chosen file or line), and d1 sees
only those. The LLM's loop keeps the request, a short running summary, and
the last few tool results. Long outputs are clipped at the tool, not later.

## Lifecycle

1. **Recall.** d1 chooses among the stored procedures' example requests, plus
   "none". This is the existing `recall` node, which beat abstract `when`
   criteria in g4. The chosen procedure's `entry` nouls then reject false
   matches.
2. **Run.** d1 walks the graph. Every node answer has a calibrated
   probability. Below the node's threshold, the walk stops at that node.
3. **Handoff, node-scoped.** The LLM gets the procedure, the state so far and
   the stuck node. It finishes the task from there, then **patches** the
   graph: a new option source, a split question, a new branch. The patch is a
   new version; the old one is kept.
4. **Miss → author.** When recall says "none", the LLM does the whole task
   with its own tool loop, which is what the pool arch now runs. Then a
   separate **compile** call turns its trace into a procedure. The call is
   directed:
   - it gets the trace, the schema, and two or three existing procedures as
     examples;
   - it must emit nodes whose options come from the project (commands or
     outputs it actually used);
   - free-text questions without a concrete referent are rejected by a linter.
5. **Admit by replay.** Before a new or patched procedure is stored, d1 runs
   it on the recorded states of the trace(s) it came from. It must reach the
   same commands, edits and answer at confident probabilities: the g-series
   round-trip, now applied to questions.
6. **Tune questions to d1.** If replay fails at a node, the LLM gets d1's
   actual answer and probabilities and rewrites that one question: more
   specific, split in two, or options narrowed. It retries a few times, then
   gives up and leaves an `llm:` leaf there. This is the part that makes the
   graph *d1-shaped*: the author learns what the runner can answer.
7. **Retire.** Use and success counts per procedure and per node. A node
   that keeps handing off gets rewritten; a procedure that keeps failing its
   entry checks loses recall priority, then is archived.

Every step is a trace record with template, version and author. This is the
handoff tracking and versioning we already have, extended to LLM-authored
nodes.

## What it costs and where d1 wins

- First occurrence of a family: one LLM task loop, one compile call, and
  replay/tune calls (d1, cheap). Slower than plain LLM.
- Every later occurrence: zero LLM calls when the graph covers it; one scoped
  call per stuck node otherwise. d1 runs about 50–200 ms per question, so a
  5-node walk costs well under a second of model time.
- A bigger author (an endpoint LLM) makes better procedures, not slower
  runs. Model size and run speed are decoupled, which is the whole point.

## How to evaluate it (replacing dev/heldout pass rates)

The product claim is: "after the user has done a kind of task once or twice,
dbox does it again fast and correctly without an LLM." So the benchmark is
**episodic**:

- **Task families**, each with 4–6 variants in one project. For example:
  - config lookups across environments;
  - version bumps;
  - add a function/route/test following an existing pattern;
  - log questions over different jobs and dates;
  - rename X to Y.

  Variants differ in names and values, and sometimes in shape (a new env
  file, a key that moved).
- **Run in order.** Variant 1 is a miss, so the LLM authors. Variants 2..n
  should be served by d1.
- **Measures per family:**
  - success on variants 2..n;
  - LLM calls on variants 2..n (the target is near 0);
  - wall time;
  - how many authoring and patch calls it took to converge;
  - executions per task, as a host would see them.
- **Baselines:**
  - LLM-alone on every variant: the quality ceiling and the cost we want to
    undercut;
  - the hand-seeded library alone (the floor).
- **Held-out:**
  - new families in a new project, which should fall back to the LLM
    gracefully and grow;
  - new variants of known families that break assumptions (a moved key, a
    renamed directory). These test patching, not memorising.
- **No tuning on the held-out families.** The seed library stays small and
  generic. Anything specific must come from the LLM.

## What stays and what goes

**Stays:**
- the sandbox: containment and repeatability only;
- the tmpl versioning, trace and handoff records;
- the d1, systemone and enum backends;
- `recall` and `whole_field`;
- the snippet induction code, reused for filling holes;
- the LLM tool loop (`--arch pool`, k=1), as the author's "do it once" loop
  and the fallback.

**Goes, or is off by default:**
- trial runs and probes (speculative execution does not exist on a host);
- the generic pool gates (`pool_check`, `pool_final`, `pool_done`,
  `pool_reveal`, `pool_lead`);
- k=4 sampling.

They stay in git history and the journal as negative results.

## Decided (2026-12-02)

- Author: Gemma-4-E4B as the stand-in for a user's large endpoint LLM; LFM3
  as the floor. Report both.
- Edits: templated edits for value changes, renames and "add X like Y";
  genuinely new logic stays an `llm:` leaf.
- Tools: read, write, run only (above).

## Open questions

1. **Scope of a procedure.** Per project only, or shareable across a user's
   projects with project-specific option sources? Per project first.
2. **Where the user sees growth.** E.g. "learned: config-value-lookup v1
   (3 nodes)" after a turn, with `dbox lib show/edit/rm`.
