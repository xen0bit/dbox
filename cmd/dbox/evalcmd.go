package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/xen0bit/dbox/internal/agent"
	"github.com/xen0bit/dbox/internal/eval"
	"github.com/xen0bit/dbox/internal/llm"
	"github.com/xen0bit/dbox/internal/sandbox"
	"github.com/xen0bit/dbox/internal/tmpl"
	"github.com/xen0bit/dbox/internal/trace"
)

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func runsDir() string {
	if d := os.Getenv("DBOX_RUNS"); d != "" {
		return d
	}
	return "runs"
}

// liveVersions resolves every node and llm template the flow can use.
func liveVersions(t *tmpl.Set, overrides map[string]string) (map[string]string, map[string]string) {
	vers, hashes := map[string]string{}, map[string]string{}
	for name := range t.Nodes {
		ref := name
		if v := overrides[name]; v != "" {
			ref += "@" + v
		}
		if n, err := t.Node(ref); err == nil {
			vers[name], hashes[n.ID()] = n.Version, n.DefHash
		}
	}
	for name := range t.LLMs {
		ref := name
		if v := overrides[name]; v != "" {
			ref += "@" + v
		}
		if l, err := t.LLM(ref); err == nil {
			vers[name], hashes[l.ID()] = l.Version, l.DefHash
		}
	}
	return vers, hashes
}

func init() {
	register("eval", "benchmarks: dbox eval run|board|compare|show (see --help of each)", func(ctx context.Context, args []string) error {
		if len(args) == 0 {
			return fmt.Errorf("usage: dbox eval run|board|compare|show")
		}
		switch args[0] {
		case "run":
			return evalRun(ctx, args[1:])
		case "board":
			return evalBoard(args[1:])
		case "compare":
			return evalCompare(args[1:])
		case "show":
			return evalShow(args[1:])
		}
		return fmt.Errorf("unknown eval command %q", args[0])
	})
	register("report", "melding report over trace files or a run: dbox report [RUN|FILES...]", func(ctx context.Context, args []string) error {
		var files []string
		for _, a := range args {
			if st, err := os.Stat(filepath.Join(a, "traces")); err == nil && st.IsDir() {
				m, _ := filepath.Glob(filepath.Join(a, "traces", "*.jsonl"))
				files = append(files, m...)
			} else {
				files = append(files, a)
			}
		}
		if len(files) == 0 {
			m, _ := filepath.Glob(filepath.Join(dataDir(), "traces", "*.jsonl"))
			files = m
		}
		recs, err := trace.Read(files...)
		if err != nil {
			return err
		}
		printReport(recs)
		return nil
	})
}

func evalRun(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("eval run", flag.ExitOnError)
	name := fs.String("name", "", "run name (default: timestamp)")
	noLLM := fs.Bool("no-llm", false, "decision model only")
	flow := fs.String("flow", "", "flow (default: active)")
	note := fs.String("note", "", "what this run tests")
	bench := fs.String("bench", "bench", "bench directory")
	denyLLM := fs.String("deny-llm", "", "LLM templates that get no text (comma list)")
	oracleFile := fs.String("oracle", "", "oracle entries (exp E2): a stronger model's text served for --oracle-roles")
	oracleRoles := fs.String("oracle-roles", "propose,write_block", "LLM templates the oracle answers")
	grow := fs.Bool("grow", false, "let the agent learn snippets into the run's store")
	storeFrom := fs.String("store", "", "start from a copy of this learned store (a dir, or a run name)")
	decider := fs.String("decide", "d1", "decision model: d1, d1-enum, URL of a /v1/systemone server, or split:URL")
	llmModel := fs.String("llm-model", "", "GGUF for the LLM (default LFM3-1.7B)")
	llmURL := fs.String("llm-url", "", "use a running llama-server instead of starting one")
	llmServerTmpl := fs.Bool("llm-server-template", false, "render prompts with the model's own chat template (non-ChatML models)")
	arch := fs.String("arch", "flow", "agent architecture: flow (snippet graph) or pool (LLM proposes K, decision model picks)")
	poolK := fs.Int("k", 1, "pool: samples per prompt per step")
	poolPrompts := fs.String("prompts", "act:mixed", "pool: LLM prompt variants (comma list)")
	poolSnip := fs.Bool("pool-snippets", false, "pool: add the decision model's snippet composition as a candidate")
	poolExtract := fs.Bool("pool-extract", true, "pool: add output lines as reply candidates")
	poolSelect := fs.String("select", "greedy", "pool: which sampled command runs: greedy | vote | decide")
	poolStop := fs.String("stop", "llm", "pool: who stops: llm | decide | either | choice | limit")
	poolStopAt := fs.Float64("stop-at", 0.5, "pool: pool_stop P(done) threshold")
	poolCheckAt := fs.Float64("check-at", 0.5, "pool: stop=verify sends an answer back below this P(supported)")
	poolSeed := fs.Int("seed", 0, "pool: seed offset for samples")
	poolProbe := fs.Bool("probe", false, "pool: try each edit candidate, run a check, undo; the picker sees the results")
	poolReply := fs.String("reply", "greedy", "pool: which reply: greedy | decide")
	var nodes multiFlag
	fs.Var(&nodes, "node", "template version override NAME@VER (repeatable)")
	fs.Parse(args)
	t, err := tmpl.Load(templatesDir())
	if err != nil {
		return err
	}
	overrides := map[string]string{}
	for _, n := range nodes {
		k, v, _ := strings.Cut(n, "@")
		overrides[k] = v
	}
	tasks, err := eval.LoadTasks(*bench, fs.Args())
	if err != nil {
		return err
	}
	if len(tasks) == 0 {
		return fmt.Errorf("no tasks matched")
	}
	if *name == "" {
		*name = time.Now().Format("20060102-150405")
		if *noLLM {
			*name += "-nollm"
		}
	}
	out := filepath.Join(runsDir(), *name)
	if _, err := os.Stat(out); err == nil {
		return fmt.Errorf("run %s exists", out)
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	d, err := openDecider(ctx, *decider)
	if err != nil {
		return err
	}
	var g llm.Generator
	if !*noLLM {
		if *llmURL != "" {
			g = &llm.Client{URL: *llmURL, HTTP: &http.Client{}, ServerTemplate: *llmServerTmpl}
		} else {
			s, err := llm.Start(ctx, llm.ServerConfig{Model: *llmModel, LogPath: filepath.Join(out, "llama-server.log")})
			if err != nil {
				return err
			}
			defer s.Stop()
			s.ServerTemplate = *llmServerTmpl
			g = s
		}
	}
	wasm, err := sandbox.FindWasm()
	if err != nil {
		return err
	}
	vers, hashes := liveVersions(t, overrides)
	fl, err := t.Flow(*flow)
	if err != nil {
		return err
	}
	storeDir := filepath.Join(out, "store")
	if *storeFrom != "" {
		from := *storeFrom
		if st, err := os.Stat(filepath.Join(runsDir(), from, "store")); err == nil && st.IsDir() {
			from = filepath.Join(runsDir(), from, "store")
		}
		if err := tmpl.CopyStore(from, storeDir); err != nil {
			return err
		}
	}
	store, err := tmpl.OpenStore(storeDir)
	if err != nil {
		return err
	}
	meta := eval.Meta{Decide: *decider, LLMModel: *llmModel + *llmURL, Name: *name, Started: time.Now(), Flow: fl.Flow, LLM: !*noLLM, Versions: vers, DefHash: hashes, Tasks: len(tasks), Note: *note,
		StoreFrom: *storeFrom, Grow: *grow, LearnedStart: store.Count()}
	writeMeta := func() {
		mb, _ := json.MarshalIndent(meta, "", "  ")
		os.WriteFile(filepath.Join(out, "meta.json"), mb, 0o644)
	}
	writeMeta()
	var orc *agent.Oracle
	if *oracleFile != "" {
		if orc, err = agent.LoadOracle(*oracleFile, strings.Split(*oracleRoles, ",")); err != nil {
			return err
		}
		meta.Note += fmt.Sprintf(" [oracle %s: %s]", filepath.Base(*oracleFile), *oracleRoles)
		writeMeta()
	}
	deny := map[string]bool{}
	for _, d := range strings.Split(*denyLLM, ",") {
		if d = strings.TrimSpace(d); d != "" {
			deny[d] = true
		}
	}
	if len(deny) > 0 {
		meta.Note += " [deny " + *denyLLM + "]"
		writeMeta()
	}
	var pool *agent.Pool
	if *arch == "pool" {
		pool = &agent.Pool{K: *poolK, Prompts: strings.Split(*poolPrompts, ","), Snippets: *poolSnip, Extract: *poolExtract,
			Select: *poolSelect, Stop: *poolStop, StopAt: *poolStopAt, Reply: *poolReply, CheckAt: *poolCheckAt, Seed: *poolSeed, Probe: *poolProbe}
		meta.Arch = fmt.Sprintf("pool k=%d prompts=%s select=%s stop=%s@%.2f/check@%.2f reply=%s snippets=%v extract=%v seed=%d probe=%v", *poolK, *poolPrompts, *poolSelect, *poolStop, *poolStopAt, *poolCheckAt, *poolReply, *poolSnip, *poolExtract, *poolSeed, *poolProbe)
		writeMeta()
	}
	r := &eval.Runner{Pool: pool, DenyLLM: deny, Oracle: orc, BenchDir: *bench, T: t, Flow: *flow, D: d, G: g, Versions: overrides, Wasm: wasm, Store: store, Grow: *grow,
		CacheDir: filepath.Join(cacheDir(), "wazero"), OutDir: out, Log: func(f string, a ...any) { fmt.Fprintf(os.Stderr, f, a...) }}
	fmt.Fprintf(os.Stderr, "run %s: %d tasks, llm=%v\n", *name, len(tasks), !*noLLM)
	res, err := r.Run(ctx, tasks)
	if err != nil {
		return err
	}
	meta.LearnedEnd = store.Count()
	writeMeta()
	printAggregate(*name, eval.Sum(res))
	fmt.Printf("  store: %d -> %d learned snippets (%s)\n", meta.LearnedStart, meta.LearnedEnd, storeDir)
	return nil
}

func printAggregate(name string, a eval.Aggregate) {
	fmt.Printf("\n%s: %d/%d passed (%.0f%%)\n", name, a.Passed, a.Tasks, 100*float64(a.Passed)/float64(max(a.Tasks, 1)))
	fmt.Printf("  decision share %.2f   chars by source %v\n", a.DecisionShare(), a.Chars)
	fmt.Printf("  tasks without LLM: %d (%d passed)   llm calls %d   handoffs %d (think %d, seamless %d, write %d, resolved %d)\n",
		a.TasksNoLLM, a.PassNoLLM, a.LLMCalls, a.Handoffs, a.Think, a.Seamless, a.Write, a.Resolved)
	fmt.Printf("  time: decision %.1fs  llm %.1fs  wall %.1fs\n", a.DecisionMS/1000, a.LLMMS/1000, a.Seconds)
	fmt.Printf("  oracle calls: %d\n", a.OracleCalls)
	fmt.Printf("  grow: %d tried, %d admitted; steps from learned snippets: %d\n", a.GrowTried, a.Grown, a.LearnedUsed)
	if len(a.HandoffWhere) > 0 {
		var ks []string
		for k := range a.HandoffWhere {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		var parts []string
		for _, k := range ks {
			parts = append(parts, fmt.Sprintf("%s=%d", k, a.HandoffWhere[k]))
		}
		fmt.Printf("  handoffs by place: %s\n", strings.Join(parts, " "))
	}
}

func evalBoard(args []string) error {
	t, _ := tmpl.Load(templatesDir())
	fmt.Printf("%-28s %-6s %7s %6s %6s %6s %7s %7s %9s %s\n", "run", "llm", "pass", "share", "noLLM", "hand", "seaml", "dec_s", "store", "notes")
	for _, dir := range eval.RunDirs(runsDir()) {
		m, rs, err := eval.LoadRun(dir)
		if err != nil {
			continue
		}
		a := eval.Sum(rs)
		stale := staleness(t, m)
		fmt.Printf("%-28s %-6v %3d/%-3d %6.2f %6d %6d %7d %7.1f %4d→%-4d %s%s\n", filepath.Base(dir), m.LLM, a.Passed, a.Tasks, a.DecisionShare(),
			a.PassNoLLM, a.Handoffs, a.Seamless, a.DecisionMS/1000, m.LearnedStart, m.LearnedEnd, stale, m.Note)
	}
	return nil
}

// staleness names templates whose definition changed since the run.
func staleness(t *tmpl.Set, m eval.Meta) string {
	if t == nil {
		return ""
	}
	var changed []string
	for id, h := range m.DefHash {
		name, ver, _ := strings.Cut(id, "@")
		cur := ""
		if n, err := t.Node(id); err == nil && t.Nodes[name] != nil {
			cur = n.DefHash
		} else if l, err := t.LLM(id); err == nil {
			cur = l.DefHash
		}
		if cur != "" && cur != h {
			changed = append(changed, name+"@"+ver)
		}
	}
	if len(changed) == 0 {
		return ""
	}
	sort.Strings(changed)
	return "STALE(" + strings.Join(changed, ",") + ") "
}

func evalCompare(args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("usage: dbox eval compare RUN_A RUN_B")
	}
	load := func(n string) (map[string]eval.Result, error) {
		dir := n
		if _, err := os.Stat(dir); err != nil {
			dir = filepath.Join(runsDir(), n)
		}
		_, rs, err := eval.LoadRun(dir)
		m := map[string]eval.Result{}
		for _, r := range rs {
			m[r.Task] = r
		}
		return m, err
	}
	a, err := load(args[0])
	if err != nil {
		return err
	}
	b, err := load(args[1])
	if err != nil {
		return err
	}
	var ids []string
	for id := range b {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	fixed, broke := 0, 0
	for _, id := range ids {
		ra, ok := a[id]
		rb := b[id]
		switch {
		case !ok:
			fmt.Printf("new    %-28s pass=%v\n", id, rb.Pass)
		case !ra.Pass && rb.Pass:
			fixed++
			fmt.Printf("FIXED  %-28s llm %d->%d share %.2f->%.2f\n", id, ra.Stats.LLMCalls, rb.Stats.LLMCalls, ra.Stats.DecisionShare(), rb.Stats.DecisionShare())
		case ra.Pass && !rb.Pass:
			broke++
			fmt.Printf("BROKE  %-28s %s | %s\n", id, rb.Why, oneLine(rb.Reply, 60))
		case ra.Stats.LLMCalls != rb.Stats.LLMCalls:
			fmt.Printf("       %-28s pass=%v llm %d->%d\n", id, rb.Pass, ra.Stats.LLMCalls, rb.Stats.LLMCalls)
		}
	}
	fmt.Printf("fixed %d, broke %d\n", fixed, broke)
	return nil
}

func evalShow(args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("usage: dbox eval show RUN TASK")
	}
	dir := filepath.Join(runsDir(), args[0])
	_, rs, err := eval.LoadRun(dir)
	if err != nil {
		return err
	}
	for _, r := range rs {
		if r.Task != args[1] {
			continue
		}
		fmt.Printf("%s pass=%v %s\nreply: %s\n", r.Task, r.Pass, r.Why, r.Reply)
		recs, err := trace.Read(r.TraceFile)
		if err != nil {
			return err
		}
		printTrace(recs)
		if r.Diff != "" {
			fmt.Println(r.Diff)
		}
	}
	return nil
}

func printTrace(recs []trace.Record) {
	for _, r := range recs {
		switch r.Kind {
		case trace.KindNode:
			fmt.Printf("  %d.%d %-16s %-30s %5dtok %6.1fms %s\n", r.Turn, r.Step, r.Node, r.Role, r.Tokens, r.MS, summarize(r.Outcomes))
		case trace.KindLLM:
			fmt.Printf("  %d.%d %-16s %-30s %5dgen %6.1fms %q\n", r.Turn, r.Step, r.Template, "llm", r.GenTokens, r.MS, oneLine(r.Text, 100))
		case trace.KindHandoff:
			h := r.Handoff
			fmt.Printf("  %d.%d   ↪ handoff %s %s (%s) resolved=%v copied=%d %.2f->%.2f\n", r.Turn, r.Step, h.Mode, h.Where, h.Reason, h.Resolved, h.CopiedFromLLM, h.BeforeProb, h.AfterProb)
		case trace.KindStep:
			fmt.Printf("  %d.%d   ▶ %s [%s] %q (%s) exit=%v\n      %s\n", r.Turn, r.Step, r.Action, r.Snippet, oneLine(r.Text, 100), provString(r.Prov), deref(r.ExitCode), oneLine(r.Output, 140))
		case trace.KindTurn:
			fmt.Printf("  turn %d: %s %.0fms\n", r.Turn, r.Outcome, r.MS)
		}
	}
}

func deref(p *int) any {
	if p == nil {
		return "-"
	}
	return *p
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		s = s[:n] + "…"
	}
	return s
}

func printReport(recs []trace.Record) {
	s := eval.Summarize(recs)
	turns := 0
	for _, r := range recs {
		if r.Kind == trace.KindTurn {
			turns++
		}
	}
	fmt.Printf("turns %d   decision calls %d (%.1fs, %d tokens)   llm calls %d (%.1fs, %d generated tokens)\n",
		turns, s.DecisionCalls, s.DecisionMS/1000, s.DecisionTokens, s.LLMCalls, s.LLMMS/1000, s.LLMGenTokens)
	fmt.Printf("decision share %.2f   chars by source %v\n", s.DecisionShare(), s.Chars)
	fmt.Printf("handoffs %d: think %d (seamless %d), write %d, resolved %d   by place %v\n", s.Handoffs, s.ThinkHandoffs, s.Seamless, s.WriteHandoffs, s.Resolved, s.HandoffWhere)
	// per node confidence summary
	type agg struct {
		n     int
		ms    float64
		probs []float64
	}
	nodes := map[string]*agg{}
	for _, r := range recs {
		if r.Kind != trace.KindNode {
			continue
		}
		g := nodes[r.Node]
		if g == nil {
			g = &agg{}
			nodes[r.Node] = g
		}
		g.n++
		g.ms += r.MS
		b, _ := json.Marshal(r.Outcomes)
		var m map[string]tmpl.Outcome
		json.Unmarshal(b, &m)
		for _, o := range m {
			g.probs = append(g.probs, o.Prob)
		}
	}
	var names []string
	for n := range nodes {
		names = append(names, n)
	}
	sort.Strings(names)
	fmt.Printf("\n%-20s %6s %8s %8s %8s\n", "node", "calls", "avg ms", "p<0.3", "median p")
	for _, n := range names {
		g := nodes[n]
		sort.Float64s(g.probs)
		low := 0
		for _, p := range g.probs {
			if p < 0.3 {
				low++
			}
		}
		med := 0.0
		if len(g.probs) > 0 {
			med = g.probs[len(g.probs)/2]
		}
		fmt.Printf("%-20s %6d %8.1f %7.0f%% %8.2f\n", n, g.n, g.ms/float64(g.n), 100*float64(low)/float64(max(len(g.probs), 1)), med)
	}
}
