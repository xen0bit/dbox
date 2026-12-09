// Package eval runs benchmark tasks end to end: each task gets a fresh
// sandbox with its fixture mounted, one agent turn (or several prompts),
// and a check that runs in the same sandbox afterwards. Results and traces
// land in runs/<run>/ for boards, comparisons and calibration datasets.
package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/xen0bit/dbox/internal/agent"
	"github.com/xen0bit/dbox/internal/sandbox"
	"github.com/xen0bit/dbox/internal/trace"
)

// Task is one benchmark task (bench/tasks/*.yaml).
type Task struct {
	ID      string   `yaml:"id"`
	Fixture string   `yaml:"fixture"` // relative to the bench dir
	Prompt  string   `yaml:"prompt"`
	Prompts []string `yaml:"prompts"` // multi-turn: run in order, check after the last
	Check   Check    `yaml:"check"`
	Tags    []string `yaml:"tags"`
	Family  string   `yaml:"family"` // episodic: variants of one family run in order, sharing the library
	Note    string   `yaml:"note"`
	Path    string   `yaml:"-"`
}

// Check decides pass/fail.
type Check struct {
	// Answer: the final reply must match this regexp (case-insensitive).
	Answer string `yaml:"answer"`
	// AnswerAll: the reply must match every one of these.
	AnswerAll []string `yaml:"answer_all"`
	// NotAnswer: the reply must not match.
	NotAnswer string `yaml:"not_answer"`
	// Script: shell run in the sandbox (cwd /work) after the episode; exit 0 passes.
	Script string `yaml:"script"`
	// Unchanged: no file may have changed (read-only tasks).
	Unchanged bool `yaml:"unchanged"`
	// Changed: these files must have pending changes.
	Changed []string `yaml:"changed"`
}

// LoadTasks reads bench/tasks/*.yaml, filtered by ids or tags (empty: all).
func LoadTasks(benchDir string, filter []string) ([]*Task, error) {
	files, _ := filepath.Glob(filepath.Join(benchDir, "tasks", "*.yaml"))
	sort.Strings(files)
	want := map[string]bool{}
	for _, f := range filter {
		want[f] = true
	}
	var out []*Task
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		dec := yaml.NewDecoder(strings.NewReader(string(b)))
		dec.KnownFields(true)
		for {
			var t Task
			if err := dec.Decode(&t); err != nil {
				if err.Error() == "EOF" {
					break
				}
				return nil, fmt.Errorf("%s: %w", f, err)
			}
			if t.ID == "" {
				continue
			}
			t.Path = f
			if t.Prompt != "" {
				t.Prompts = append([]string{t.Prompt}, t.Prompts...)
			}
			ok := len(want) == 0 || want[t.ID]
			for _, tag := range t.Tags {
				ok = ok || want[tag]
			}
			if ok {
				tt := t
				out = append(out, &tt)
			}
		}
	}
	return out, nil
}

// Result is one task's outcome.
type Result struct {
	Task      string   `json:"task"`
	Family    string   `json:"family,omitempty"`
	Tags      []string `json:"tags"`
	Pass      bool     `json:"pass"`
	Why       string   `json:"why,omitempty"`
	Reply     string   `json:"reply"`
	Error     string   `json:"error,omitempty"`
	Seconds   float64  `json:"seconds"`
	Steps     int      `json:"steps"`
	Commands  []string `json:"commands"`
	Diff      string   `json:"diff,omitempty"`
	TraceFile string   `json:"trace"`
	Stats     Stats    `json:"stats"`
}

// Stats summarise one episode's trace: the melding metrics.
type Stats struct {
	DecisionCalls  int     `json:"decision_calls"`
	DecisionMS     float64 `json:"decision_ms"`
	DecisionTokens int     `json:"decision_tokens"`
	LLMCalls       int     `json:"llm_calls"`
	LLMMS          float64 `json:"llm_ms"`
	LLMGenTokens   int     `json:"llm_gen_tokens"`
	Handoffs       int     `json:"handoffs"`
	ThinkHandoffs  int     `json:"think_handoffs"`
	WriteHandoffs  int     `json:"write_handoffs"`
	Seamless       int     `json:"seamless"` // think handoffs resolved by copying from the LLM
	Resolved       int     `json:"resolved"`
	// Characters of executed/replied text by source.
	Chars map[string]int `json:"chars"`
	// HandoffWhere counts handoffs by place.
	HandoffWhere map[string]int `json:"handoff_where"`
	ExecMS       float64        `json:"exec_ms"`
	OracleCalls  int            `json:"oracle_calls"`
	Grown        int            `json:"grown"`
	GrowTried    int            `json:"grow_tried"`
	LearnedUsed  int            `json:"learned_used"` // steps whose text came from a learned snippet
}

// DecisionShare is the share of produced characters not written by the LLM.
func (s Stats) DecisionShare() float64 {
	total, llmc := 0, 0
	for k, n := range s.Chars {
		total += n
		if k == "llm" {
			llmc += n
		}
	}
	if total == 0 {
		return 0
	}
	return 1 - float64(llmc)/float64(total)
}

// Summarize computes Stats from trace records.
func Summarize(recs []trace.Record) Stats {
	s := Stats{Chars: map[string]int{}, HandoffWhere: map[string]int{}}
	for _, r := range recs {
		switch r.Kind {
		case trace.KindNode:
			s.DecisionCalls++
			s.DecisionMS += r.MS
			s.DecisionTokens += r.Tokens
		case trace.KindLLM:
			if strings.HasPrefix(r.Template, "oracle:") {
				s.OracleCalls++
				break
			}
			s.LLMCalls++
			s.LLMMS += r.MS
			s.LLMGenTokens += r.GenTokens
		case trace.KindHandoff:
			h := r.Handoff
			s.Handoffs++
			where := h.Where
			if i := strings.IndexAny(where, ":."); i > 0 {
				where = where[:i]
			}
			s.HandoffWhere[where+"/"+h.Mode]++
			if h.Mode == "think" {
				s.ThinkHandoffs++
				if h.Resolved && h.CopiedFromLLM > 0 {
					s.Seamless++
				}
			} else {
				s.WriteHandoffs++
			}
			if h.Resolved {
				s.Resolved++
			}
		case "grow":
			s.GrowTried++
			if strings.HasPrefix(r.Outcome, "admitted") {
				s.Grown++
			}
		case trace.KindStep:
			if strings.HasPrefix(r.Snippet, "learned_") {
				s.LearnedUsed++
			}
			for _, p := range r.Prov {
				src := p.Source
				if src == "copy_weak" {
					src = "copy"
				}
				s.Chars[src] += p.Chars
			}
			if r.Action == "run_command" {
				s.ExecMS += r.MS
			}
		}
	}
	return s
}

// Runner holds what tasks share: the agent's configuration (models,
// library, limits) and where the benchmark lives.
type Runner struct {
	BenchDir string
	Agent    agent.Config // W and Trace are set per task; the Cache persists across tasks (episodic)
	Wasm     string
	CacheDir string
	OutDir   string // runs/<name>
	Log      func(format string, args ...any)
}

func (r *Runner) logf(f string, a ...any) {
	if r.Log != nil {
		r.Log(f, a...)
	}
}

type booted struct {
	w   *sandbox.Workspace
	err error
}

// Run runs tasks in order, pre-booting the next task's sandbox while the
// current one runs (the decision model and LLM are serial anyway).
func (r *Runner) Run(ctx context.Context, tasks []*Task) ([]Result, error) {
	if err := os.MkdirAll(filepath.Join(r.OutDir, "traces"), 0o755); err != nil {
		return nil, err
	}
	boot := func(t *Task) chan booted {
		ch := make(chan booted, 1)
		go func() {
			dir := ""
			if t.Fixture != "" {
				dir = filepath.Join(r.BenchDir, t.Fixture)
			}
			w, err := sandbox.Open(ctx, sandbox.Config{Wasm: r.Wasm, HostDir: dir, CacheDir: r.CacheDir})
			ch <- booted{w, err}
		}()
		return ch
	}
	var results []Result
	resF, err := os.Create(filepath.Join(r.OutDir, "results.jsonl"))
	if err != nil {
		return nil, err
	}
	defer resF.Close()
	enc := json.NewEncoder(resF)
	var next chan booted
	if len(tasks) > 0 {
		next = boot(tasks[0])
	}
	for i, t := range tasks {
		b := <-next
		if i+1 < len(tasks) && os.Getenv("DBOX_NO_PREBOOT") == "" {
			next = boot(tasks[i+1])
		}
		res := r.runOne(ctx, t, b)
		if i+1 < len(tasks) && os.Getenv("DBOX_NO_PREBOOT") != "" {
			next = boot(tasks[i+1])
		}
		results = append(results, res)
		enc.Encode(res)
		mark := "FAIL"
		if res.Pass {
			mark = "pass"
		}
		r.logf("%s %-28s %5.1fs steps=%d llm=%d handoffs=%d share=%.2f  %s\n", mark, t.ID, res.Seconds, res.Steps, res.Stats.LLMCalls, res.Stats.Handoffs, res.Stats.DecisionShare(), oneLine(res.Why+" "+res.Reply, 90))
		if ctx.Err() != nil {
			break
		}
	}
	return results, nil
}

func (r *Runner) runOne(ctx context.Context, t *Task, b booted) (res Result) {
	res = Result{Task: t.ID, Family: t.Family, Tags: t.Tags}
	start := time.Now()
	defer func() { res.Seconds = time.Since(start).Seconds() }()
	if b.err != nil {
		res.Error, res.Why = b.err.Error(), "sandbox"
		return res
	}
	w := b.w
	defer w.Close()
	tw, err := trace.Open(filepath.Join(r.OutDir, "traces"), t.ID)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.TraceFile = tw.Path()
	cfg := r.Agent
	cfg.W, cfg.Trace = w, tw
	a := agent.New(cfg)
	a.SetFiles(agent.ListFiles(ctx, w, 400))
	for _, p := range t.Prompts {
		tctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		reply, err := a.Turn(tctx, p)
		cancel()
		res.Reply = reply
		if err != nil {
			res.Error = err.Error()
			break
		}
	}
	tw.Close()
	recs, _ := trace.Read(tw.Path())
	res.Stats = Summarize(recs)
	for _, rec := range recs {
		if rec.Kind == trace.KindStep && rec.Action != "reply" {
			res.Steps++
			res.Commands = append(res.Commands, rec.Text)
		}
	}
	res.Diff = w.Diff()
	if res.Error != "" {
		res.Why = "error"
		return res
	}
	res.Pass, res.Why = check(ctx, t.Check, res, w)
	return res
}

func check(ctx context.Context, c Check, res Result, w *sandbox.Workspace) (bool, string) {
	if c.Answer != "" {
		re, err := regexp.Compile("(?is)" + c.Answer)
		if err != nil {
			return false, "bad answer regexp: " + err.Error()
		}
		if !re.MatchString(res.Reply) {
			return false, "answer mismatch"
		}
	}
	for _, a := range c.AnswerAll {
		re, err := regexp.Compile("(?is)" + a)
		if err != nil {
			return false, "bad answer regexp: " + err.Error()
		}
		if !re.MatchString(res.Reply) {
			return false, "answer lacks " + a
		}
	}
	if c.NotAnswer != "" {
		if re, err := regexp.Compile("(?is)" + c.NotAnswer); err == nil && re.MatchString(res.Reply) {
			return false, "forbidden answer"
		}
	}
	changes := w.Changes()
	if c.Unchanged && len(changes) > 0 {
		return false, fmt.Sprintf("changed %d files", len(changes))
	}
	for _, want := range c.Changed {
		found := false
		for _, ch := range changes {
			if ch.Path == want {
				found = true
			}
		}
		if !found {
			return false, "not changed: " + want
		}
	}
	if c.Script != "" {
		r, err := w.Exec(ctx, c.Script, sandbox.ExecOptions{Timeout: 60 * time.Second})
		if err != nil {
			return false, "check: " + err.Error()
		}
		if r.ExitCode != 0 {
			return false, "check script: " + oneLine(r.Stdout+r.Stderr, 120)
		}
	}
	return true, ""
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		s = s[:n] + "…"
	}
	return s
}

// ---- boards ----

// Run metadata, written beside results.
type Meta struct {
	Name         string            `json:"name"`
	Started      time.Time         `json:"started"`
	Flow         string            `json:"flow"`
	LLM          bool              `json:"llm"`
	Versions     map[string]string `json:"versions"` // every node/llm template actually live, name -> version
	DefHash      map[string]string `json:"def_hash"` // name@version -> def hash at run time
	Tasks        int               `json:"tasks"`
	Note         string            `json:"note,omitempty"`
	StoreFrom    string            `json:"store_from,omitempty"`
	Grow         bool              `json:"grow"`
	LearnedStart int               `json:"learned_start"`
	LearnedEnd   int               `json:"learned_end"`
	Decide       string            `json:"decide,omitempty"`
	LLMModel     string            `json:"llm_model,omitempty"`
	Arch         string            `json:"arch,omitempty"`
}

// LoadRun reads runs/<name>/{meta.json,results.jsonl}.
func LoadRun(dir string) (Meta, []Result, error) {
	var m Meta
	if b, err := os.ReadFile(filepath.Join(dir, "meta.json")); err == nil {
		json.Unmarshal(b, &m)
	}
	f, err := os.Open(filepath.Join(dir, "results.jsonl"))
	if err != nil {
		return m, nil, err
	}
	defer f.Close()
	var out []Result
	dec := json.NewDecoder(f)
	for dec.More() {
		var r Result
		if err := dec.Decode(&r); err != nil {
			return m, out, err
		}
		out = append(out, r)
	}
	return m, out, nil
}

// Aggregate is a run's totals.
type Aggregate struct {
	Tasks, Passed                 int
	Seconds                       float64
	DecisionMS, LLMMS             float64
	LLMCalls, Handoffs            int
	Think, Write, Seamless        int
	Resolved                      int
	Chars                         map[string]int
	HandoffWhere                  map[string]int
	PassNoLLM, TasksNoLLM         int // tasks finished without any LLM call
	Grown, GrowTried, LearnedUsed int
	OracleCalls                   int
}

// Sum aggregates results.
func Sum(rs []Result) Aggregate {
	a := Aggregate{Chars: map[string]int{}, HandoffWhere: map[string]int{}}
	for _, r := range rs {
		a.Tasks++
		if r.Pass {
			a.Passed++
		}
		a.Seconds += r.Seconds
		a.DecisionMS += r.Stats.DecisionMS
		a.LLMMS += r.Stats.LLMMS
		a.LLMCalls += r.Stats.LLMCalls
		a.Handoffs += r.Stats.Handoffs
		a.Think += r.Stats.ThinkHandoffs
		a.Write += r.Stats.WriteHandoffs
		a.Seamless += r.Stats.Seamless
		a.Resolved += r.Stats.Resolved
		a.Grown += r.Stats.Grown
		a.OracleCalls += r.Stats.OracleCalls
		a.GrowTried += r.Stats.GrowTried
		a.LearnedUsed += r.Stats.LearnedUsed
		for k, v := range r.Stats.Chars {
			a.Chars[k] += v
		}
		for k, v := range r.Stats.HandoffWhere {
			a.HandoffWhere[k] += v
		}
		if r.Stats.LLMCalls == 0 {
			a.TasksNoLLM++
			if r.Pass {
				a.PassNoLLM++
			}
		}
	}
	return a
}

// DecisionShare over all produced characters.
func (a Aggregate) DecisionShare() float64 {
	return Stats{Chars: a.Chars}.DecisionShare()
}

// RunDirs lists run directories under runsDir, oldest first.
func RunDirs(runsDir string) []string {
	ents, _ := os.ReadDir(runsDir)
	var out []string
	for _, e := range ents {
		if e.IsDir() {
			if _, err := os.Stat(filepath.Join(runsDir, e.Name(), "results.jsonl")); err == nil {
				out = append(out, filepath.Join(runsDir, e.Name()))
			}
		}
	}
	sort.Strings(out)
	return out
}

// WG is a tiny helper for tests.
var _ sync.Locker = (*sync.Mutex)(nil)

// FamilyRow summarises one task family: the first variant (expected to miss
// the library) against the later ones (expected to be served by it).
type FamilyRow struct {
	Family              string
	FirstPass           bool
	FirstLLM, FirstExec int
	Later, LaterPass    int
	LaterLLM, LaterExec int // totals over later variants
}

// Families groups results by family, in run order.
func Families(res []Result) []FamilyRow {
	var out []FamilyRow
	idx := map[string]int{}
	for _, r := range res {
		if r.Family == "" {
			continue
		}
		i, ok := idx[r.Family]
		if !ok {
			idx[r.Family] = len(out)
			out = append(out, FamilyRow{Family: r.Family, FirstPass: r.Pass, FirstLLM: r.Stats.LLMCalls, FirstExec: len(r.Commands)})
			continue
		}
		f := &out[i]
		f.Later++
		if r.Pass {
			f.LaterPass++
		}
		f.LaterLLM += r.Stats.LLMCalls
		f.LaterExec += len(r.Commands)
	}
	return out
}
