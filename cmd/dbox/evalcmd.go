package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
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
	note := fs.String("note", "", "what this run tests")
	bench := fs.String("bench", "bench", "bench directory")
	decider := fs.String("decide", "d1", "decision model: d1, d1-enum, URL of a /v1/systemone server, or split:URL")
	llmURL := fs.String("llm-url", "", "the LLM: a running OpenAI-compatible server (default: start llama-server with --llm-model)")
	llmModel := fs.String("llm-model", "", "GGUF to start llama-server with when no --llm-url")
	loopThink := fs.String("loop-think", "", "reasoning effort for the LLM loop (e.g. medium); empty: thinking off")
	authorURL := fs.String("author-url", "", "the author LLM (default: the LLM)")
	authorThink := fs.String("author-think", "", "reasoning effort for authoring calls (author, judge, gates)")
	arch := fs.String("arch", "lib", "lib: library + d1 first, the LLM when d1 cannot; loop: the LLM alone")
	libSeed := fs.String("lib-seed", "", "start the run's library as a copy of this directory")
	learn := fs.Bool("learn", true, "lib: let the LLM add and fix procedures")
	steps := fs.Int("steps", 12, "LLM loop step limit")
	seed := fs.Int("seed", 0, "LLM sampling seed")
	attempts := fs.Int("attempts", 3, "author attempts per procedure")
	trust := fs.Int("trust", 0, "lib: results checked right (by the LLM, against the project) before a procedure serves unchecked; 0: unchecked from the start")
	spot := fs.Int("spot", 0, "lib: with --trust, check every Nth result of a trusted procedure anyway; 0: never")
	fs.Parse(args)
	tasks, err := eval.LoadTasks(*bench, fs.Args())
	if err != nil {
		return err
	}
	if len(tasks) == 0 {
		return fmt.Errorf("no tasks matched")
	}
	if *name == "" {
		*name = time.Now().Format("20060102-150405")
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
	url := *llmURL
	if url == "" {
		s, err := llm.Start(ctx, llm.ServerConfig{Model: *llmModel, LogPath: filepath.Join(out, "llama-server.log")})
		if err != nil {
			return err
		}
		defer s.Stop()
		url = s.URL
	}
	cfg := agent.Config{D: d, LLM: &llm.Client{URL: url, HTTP: &http.Client{}, Think: *loopThink},
		Steps: *steps, Seed: *seed, Attempts: *attempts, Trust: *trust, Spot: *spot, Learn: *learn, Seeds: filepath.Join(templatesDir(), "library")}
	if *authorURL != "" || *authorThink != "" {
		u := *authorURL
		if u == "" {
			u = url
		}
		cfg.Author = &llm.Client{URL: u, HTTP: &http.Client{}, Think: *authorThink}
	}
	switch *arch {
	case "lib":
		cfg.Library = filepath.Join(out, "library")
		if *libSeed != "" {
			if err := copyTree(*libSeed, cfg.Library); err != nil {
				return err
			}
		}
		if err := os.MkdirAll(cfg.Library, 0o755); err != nil {
			return err
		}
	case "loop":
	default:
		return fmt.Errorf("unknown --arch %q (lib, loop)", *arch)
	}
	wasm, err := sandbox.FindWasm()
	if err != nil {
		return err
	}
	meta := eval.Meta{Decide: *decider, LLMModel: *llmModel + *llmURL, Name: *name, Started: time.Now(), LLM: true, Tasks: len(tasks), Note: *note,
		Arch: fmt.Sprintf("%s seed=%s learn=%v steps=%d attempts=%d trust=%d spot=%d loop-think=%s author-url=%s author-think=%s", *arch, *libSeed, *learn, *steps, *attempts, *trust, *spot, *loopThink, *authorURL, *authorThink)}
	mb, _ := json.MarshalIndent(meta, "", "  ")
	os.WriteFile(filepath.Join(out, "meta.json"), mb, 0o644)
	r := &eval.Runner{Agent: cfg, BenchDir: *bench, Wasm: wasm, CacheDir: filepath.Join(cacheDir(), "wazero"), OutDir: out,
		Log: func(f string, a ...any) { fmt.Fprintf(os.Stderr, f, a...) }}
	fmt.Fprintf(os.Stderr, "run %s: %d tasks, arch=%s\n", *name, len(tasks), *arch)
	res, err := r.Run(ctx, tasks)
	if err != nil {
		return err
	}
	printAggregate(*name, eval.Sum(res))
	printFamilies(eval.Families(res))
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
	fmt.Printf("%-28s %-6s %7s %6s %6s %6s %7s %7s %9s %s\n", "run", "llm", "pass", "share", "noLLM", "hand", "seaml", "dec_s", "store", "notes")
	for _, dir := range eval.RunDirs(runsDir()) {
		m, rs, err := eval.LoadRun(dir)
		if err != nil {
			continue
		}
		a := eval.Sum(rs)
		fmt.Printf("%-28s %-6v %3d/%-3d %6.2f %6d %6d %7d %7.1f %4d→%-4d %s%s\n", filepath.Base(dir), m.LLM, a.Passed, a.Tasks, a.DecisionShare(),
			a.PassNoLLM, a.Handoffs, a.Seamless, a.DecisionMS/1000, m.LearnedStart, m.LearnedEnd, "", m.Note)
	}
	return nil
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
		var m map[string]struct {
			Prob float64 `json:"prob"`
		}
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

func printFamilies(fs []eval.FamilyRow) {
	if len(fs) == 0 {
		return
	}
	fmt.Printf("  families (first variant | later variants: pass, llm calls/task, executions/task):\n")
	for _, f := range fs {
		d := float64(max(f.Later, 1))
		fmt.Printf("    %-16s first %-4v llm=%-3d exec=%-3d | later %d/%d llm=%.1f exec=%.1f\n", f.Family, f.FirstPass, f.FirstLLM, f.FirstExec,
			f.LaterPass, f.Later, float64(f.LaterLLM)/d, float64(f.LaterExec)/d)
	}
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		t := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(t, 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(t, b, 0o644)
	})
}

// summarize is a node's outcomes on one line.
func summarize(o any) string {
	b, _ := json.Marshal(o)
	return oneLine(string(b), 160)
}

func provString(p []trace.Prov) string {
	var parts []string
	for _, x := range p {
		if x.Chars > 0 {
			parts = append(parts, fmt.Sprintf("%s:%d", x.Source, x.Chars))
		}
	}
	return strings.Join(parts, ",")
}
