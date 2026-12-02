// Package agent is dbox's melded loop. Each step:
//
//  1. the router (decision model) picks an action;
//  2. the action's text is composed from a snippet library: the decision
//     model picks a snippet (choice), fills its holes by copying spans out
//     of named sources (text reads, all holes in one pass) and verifies the
//     result (noul);
//  3. only when a readout says the decision model is unsure does the LLM
//     step in - first as a proposer whose words become a new source the
//     decision model copies from ("think": the seamless handoff), and only
//     if that fails as a writer whose text the decision model verifies
//     ("write");
//  4. the text runs in the sandbox (command), changes the edit buffer
//     (edit), or ends the turn (reply).
//
// Every request, answer, LLM call, handoff and the provenance of every
// character goes to the trace.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/xen0bit/dbox/internal/decide"
	"github.com/xen0bit/dbox/internal/llm"
	"github.com/xen0bit/dbox/internal/sandbox"
	"github.com/xen0bit/dbox/internal/tmpl"
	"github.com/xen0bit/dbox/internal/trace"
)

// Workspace is what the agent needs of the sandbox.
type Workspace interface {
	Exec(ctx context.Context, cmd string, o sandbox.ExecOptions) (sandbox.Result, error)
	ReadFile(rel string) ([]byte, error)
	WriteFile(ctx context.Context, rel string, data []byte) error
	Sync(ctx context.Context) ([]string, error)
	Changes() []sandbox.Change
}

// Agent runs turns.
type Agent struct {
	T     *tmpl.Set
	Flow  *tmpl.Flow
	D     decide.Model
	G     llm.Generator // nil: decision-only
	W     Workspace
	Trace *trace.Writer
	// Versions overrides active template versions: name -> version.
	Versions map[string]string
	// Events, when set, receives progress for the UI.
	Events func(Event)
	// Files is the project file list (set by ListFiles).
	Files []string
	// DenyLLM lists LLM templates that get no text (ablations).
	DenyLLM map[string]bool
	// Pool, when set, runs turns with the propose-many/decide-one
	// architecture (pool.go) instead of the snippet flow.
	Pool *Pool
	// Oracle stands in for the LLM on some templates (exp E2).
	Oracle *Oracle
	// Store holds learned snippets; GrowOn lets the agent add to it.
	Store  *tmpl.Store
	GrowOn bool

	conversation []Entry
	turn         int
}

// Entry is one line of earlier conversation.
type Entry struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

// Step is one executed action as the models see it.
type Step struct {
	Action   string `json:"action"`
	Text     string `json:"text"`
	Call     string `json:"call,omitempty"` // the native tool call, when it was not run_command (LLM templates render it)
	ExitCode *int   `json:"exit_code,omitempty"`
	Output   string `json:"output"`
}

// Event is a progress notice for the UI.
type Event struct {
	Kind   string // route | compose | handoff | exec | edit | reply | note
	Detail string
	Prob   float64
}

type turnState struct {
	task     string
	steps    []Step
	thought  string // the LLM's latest proposal: a source the decision model can copy from
	step     int
	handoffs int
}

// New prepares an agent from a loaded template set.
func New(t *tmpl.Set, flow string, d decide.Model, g llm.Generator, w Workspace, tr *trace.Writer) (*Agent, error) {
	f, err := t.Flow(flow)
	if err != nil {
		return nil, err
	}
	return &Agent{T: t, Flow: f, D: d, G: g, W: w, Trace: tr, Versions: map[string]string{}}, nil
}

func (a *Agent) emit(kind, detail string, p float64) {
	if a.Events != nil {
		a.Events(Event{Kind: kind, Detail: detail, Prob: p})
	}
}

func (a *Agent) node(name string) (*tmpl.Node, error) {
	if v := a.Versions[name]; v != "" {
		return a.T.Node(name + "@" + v)
	}
	return a.T.Node(name)
}

func (a *Agent) llmT(name string) (*tmpl.LLM, error) {
	if v := a.Versions[name]; v != "" {
		return a.T.LLM(name + "@" + v)
	}
	return a.T.LLM(name)
}

func (a *Agent) canHandoff(ts *turnState) bool {
	h := a.Flow.Handoff
	return (a.G != nil || a.Oracle != nil) && !h.Disabled && (h.MaxPerTurn == 0 || ts.handoffs < h.MaxPerTurn)
}

// views builds the data templates may reference (templates/views.md).
func (a *Agent) views(ts *turnState) tmpl.Views {
	lim := a.Flow.Limits
	steps := make([]Step, len(ts.steps))
	for i, s := range ts.steps {
		s.Output = clip(s.Output, lim.OutputLines, lim.OutputChars)
		steps[i] = s
	}
	conv := a.conversation
	if n := lim.HistoryTurns * 3; n > 0 && len(conv) > n {
		conv = conv[len(conv)-n:]
	}
	var changed []string
	for _, c := range a.W.Changes() {
		changed = append(changed, c.Path)
	}
	v := tmpl.Views{
		"task":         ts.task,
		"conversation": conv,
		"steps":        steps,
		"changed":      changed,
		"changed_list": strings.Join(changed, ", "),
		"thought":      ts.thought,
		"files":        a.Files,
		"dirs":         dirsOf(a.Files),
	}
	if n := len(steps); n > 0 {
		v["last"] = steps[n-1]
	}
	return v
}

// sources builds the copyable sources a hole may read, named as the fill
// template's state keys.
func (a *Agent) sources(v tmpl.Views, from []string) map[string]any {
	all := map[string]any{
		"task":                 v["task"],
		"assistant_plan":       v["thought"],
		"earlier_conversation": v["conversation"],
		"project_files":        joinList(v["files"]),
		"open_file":            v["file"],
		"line_to_change":       v["line_to_change"],
	}
	if steps, ok := v["steps"].([]Step); ok && len(steps) > 0 {
		var outs []map[string]any
		for _, s := range steps {
			outs = append(outs, map[string]any{"command": s.Text, "output": s.Output})
		}
		all["outputs"] = outs
		all["latest_output"] = steps[len(steps)-1].Output
		all["latest_command"] = steps[len(steps)-1].Text
	}
	if len(from) == 0 {
		from = a.Flow.FillSources
	}
	if len(from) == 0 {
		return all
	}
	out := map[string]any{}
	for _, k := range from {
		out[k] = all[k]
	}
	if v["thought"] != "" { // a proposal is always a source: that is what it is for
		out["assistant_plan"] = v["thought"]
	}
	return out
}

// wholeField retries holes whose span read was not ok by asking, in one
// pass, whether a short source taken whole is the value (exp E3).
func (a *Agent) wholeField(ctx context.Context, ts *turnState, act tmpl.Action, sn tmpl.Snippet, purpose string, v tmpl.Views, c *Composed, src map[string]string, groupFrom map[string][]string) error {
	if a.T.Active.Nodes["whole_field"] == "" && a.Versions["whole_field"] == "" {
		return nil
	}
	type check struct {
		Key       string `json:"key"`
		Cand      string `json:"cand"`
		Ask       string `json:"ask"`
		hole, val string
	}
	var checks []check
	cands := map[string]any{}
	for _, name := range c.Missing {
		spec := sn.Holes[name]
		if spec.Type != "" && spec.Type != "text" && spec.Type != "number" {
			continue
		}
		from := spec.From
		if len(from) == 0 {
			from = a.Flow.FillSources
		}
		all := a.sources(v, from)
		for _, k := range append(append([]string{}, from...), "assistant_plan") {
			s, ok := all[k].(string)
			s = strings.TrimSpace(s)
			if !ok || k == "task" || s == "" || len(s) > 160 || (!spec.Multiline && strings.Contains(s, "\n")) || len(checks) >= 16 {
				continue
			}
			cands[k] = s
			checks = append(checks, check{Key: fmt.Sprintf("q%d", len(checks)+1), Cand: k, Ask: spec.Ask, hole: name, val: s})
		}
	}
	if len(checks) == 0 {
		return nil
	}
	out, err := a.ask(ctx, ts, "whole_field", "whole:"+sn.ID, v.With("checks", checks, "candidates", cands, "purpose", purpose))
	if err != nil {
		return err
	}
	best := map[string]check{}
	bestP := map[string]float64{}
	for _, ch := range checks {
		o := out[ch.Key]
		if o.Outcome == "yes" && o.Prob > bestP[ch.hole] {
			best[ch.hole], bestP[ch.hole] = ch, o.Prob
		}
	}
	var missing []string
	for _, name := range c.Missing {
		ch, ok := best[name]
		if !ok {
			missing = append(missing, name)
			continue
		}
		val, valid := cleanHole(ch.val, sn.Holes[name])
		if !valid {
			missing = append(missing, name)
			continue
		}
		c.Values[name], src[name] = val, "copy"
		if ch.Cand == "assistant_plan" {
			src[name] = "thought"
			c.FromThought += len(val)
		}
		c.Probs[name+":whole"] = bestP[name]
	}
	c.Missing = missing
	if len(missing) == 0 {
		c.OK = true // pick gating is applied by the caller
	}
	return nil
}

// choose fills a hole by a choice over a list view (files, dirs).
func (a *Agent) choose(ctx context.Context, ts *turnState, act tmpl.Action, sn tmpl.Snippet, name, purpose string, v tmpl.Views) (string, float64, error) {
	spec := sn.Holes[name]
	var items []string
	switch l := v[spec.View].(type) {
	case []string:
		items = l
	}
	if len(items) == 0 {
		return "", 0, nil
	}
	if len(items) > 250 {
		items = items[:250]
	}
	options := map[string]any{}
	for _, it := range items {
		options[it] = it
	}
	node := act.Choose
	if node == "" {
		node = "choose_item"
	}
	out, err := a.ask(ctx, ts, node, "choose:"+sn.ID+":"+name, v.With("options", options, "question", spec.Ask, "purpose", purpose, "draft", sn.Template))
	if err != nil {
		return "", 0, err
	}
	o := out["item"]
	if o.Outcome == "unsure" || o.Prob < a.Flow.Handoff.HoleMinSpan {
		return "", o.Prob, nil
	}
	return fmt.Sprint(o.Value), o.Prob, nil
}

// dirsOf lists the directories holding files (sorted, unique).
func dirsOf(files []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, f := range files {
		for d := path.Dir(f); d != "." && d != "/" && !seen[d]; d = path.Dir(d) {
			seen[d] = true
			out = append(out, d)
		}
	}
	sort.Strings(out)
	return out
}

// joinList renders a list source one item per line: spans copy cleanly
// from plain lines, not from JSON arrays.
func joinList(x any) any {
	switch l := x.(type) {
	case []string:
		return strings.Join(l, "\n")
	case []any:
		var out []string
		for _, e := range l {
			out = append(out, fmt.Sprint(e))
		}
		return strings.Join(out, "\n")
	}
	return x
}

// optionText is what pick sees for a snippet: its criterion, plus example
// requests for learned snippets.
func optionText(s tmpl.Snippet) string {
	if len(s.Origins) == 0 {
		return s.When
	}
	var ex []string
	for i := len(s.Origins) - 1; i >= 0 && len(ex) < 3; i-- {
		ex = append(ex, strconv.Quote(s.Origins[i].Task))
	}
	return s.When + " Example requests: " + strings.Join(ex, "; ")
}

func clip(s string, n, c int) string {
	if n > 0 {
		l := strings.Split(strings.TrimRight(s, "\n"), "\n")
		if len(l) > n {
			s = fmt.Sprintf("[%d earlier lines omitted]\n", len(l)-n) + strings.Join(l[len(l)-n:], "\n")
		}
	}
	if c > 0 && len(s) > c {
		s = "[…]" + s[len(s)-c:]
	}
	return s
}

func ms(t time.Time) float64 { return float64(time.Since(t).Microseconds()) / 1000 }

// ask renders a node, asks the decision model, reads out, and traces.
func (a *Agent) ask(ctx context.Context, ts *turnState, nodeName, role string, v tmpl.Views) (map[string]tmpl.Outcome, error) {
	n, err := a.node(nodeName)
	if err != nil {
		return nil, err
	}
	req, err := n.Render(v)
	if err != nil {
		return nil, err
	}
	if p := os.Getenv("DBOX_LAST_REQUEST"); p != "" {
		b, _ := json.Marshal(map[string]any{"node": n.ID(), "role": role, "state": req.State, "questions": req.Questions})
		f, _ := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		f.Write(append(b, '\n'))
		f.Close()
	}
	t := time.Now()
	ans, err := a.D.Ask(ctx, req.State, req.Questions)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", n.ID(), err)
	}
	out := n.Read(ans.Raw)
	raw, _ := req.MarshalJSON()
	a.Trace.Add(trace.Record{Kind: trace.KindNode, Turn: a.turn, Step: ts.step, MS: ms(t), Node: n.ID(), DefHash: n.DefHash,
		RequestHash: req.Hash, Request: raw, Answers: ans.Raw, Outcomes: out, Tokens: ans.InputTokens, Role: role})
	return out, nil
}

// generate renders an llm template and runs it, traced.
func (a *Agent) generate(ctx context.Context, ts *turnState, name string, v tmpl.Views) (string, *llm.Response, error) {
	l, err := a.llmT(name)
	if err != nil {
		return "", nil, err
	}
	p, err := l.Render(v)
	if err != nil {
		return "", nil, err
	}
	if a.DenyLLM[name] {
		return "", &llm.Response{}, nil
	}
	if text, ok := a.Oracle.text(name, ts); ok {
		a.Trace.Add(trace.Record{Kind: trace.KindLLM, Turn: a.turn, Step: ts.step, Template: "oracle:" + name, Prompt: p, Text: text})
		return text, &llm.Response{Text: text}, nil
	}
	if a.G == nil { // oracle-only run: templates it does not cover get nothing
		return "", &llm.Response{}, nil
	}
	g, err := a.T.Grammar(l.Grammar)
	if err != nil {
		return "", nil, err
	}
	t := time.Now()
	r, err := a.G.Complete(ctx, llm.Request{Prompt: p, Grammar: g, MaxTokens: l.MaxTokens, Temperature: l.Temperature, Stop: l.Stop, NProbs: 1, CachePrompt: true})
	if err != nil {
		return "", nil, fmt.Errorf("%s: %w", l.ID(), err)
	}
	text := strings.TrimRight(strings.Trim(r.Text, "\n"), " \t\n") // keep leading indentation (code blocks)
	a.Trace.Add(trace.Record{Kind: trace.KindLLM, Turn: a.turn, Step: ts.step, MS: ms(t), Template: l.ID(), DefHash: l.DefHash,
		Prompt: p, Text: text, GenTokens: r.GeneratedTokens, Tokens: r.PromptTokens, MeanLP: r.MeanLogProb()})
	return text, r, nil
}

func (a *Agent) handoff(ts *turnState, h trace.Handoff) {
	ts.handoffs++
	a.Trace.Add(trace.Record{Kind: trace.KindHandoff, Turn: a.turn, Step: ts.step, Handoff: &h})
	state := "unresolved"
	if h.Resolved {
		state = "resolved"
	}
	if h.CopiedFromLLM > 0 {
		state += fmt.Sprintf(", copied %d chars", h.CopiedFromLLM)
	}
	a.emit("handoff", fmt.Sprintf("%s %s (%s) %s", h.Mode, h.Where, h.Reason, state), h.AfterProb)
}

// propose asks the LLM for its next command (native tool call); the text
// becomes ts.thought, a source for the decision model.
func (a *Agent) propose(ctx context.Context, ts *turnState, act tmpl.Action, v tmpl.Views) (string, *llm.Response, error) {
	text, r, err := a.generate(ctx, ts, act.Think, v)
	if err != nil {
		return "", nil, err
	}
	text = oneLine(text)
	ts.thought = text
	return text, r, nil
}

func oneLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	return s
}

// ErrStepLimit ends a turn that ran out of steps.
var ErrStepLimit = errors.New("step limit reached")

// Turn runs one user request to a reply.
func (a *Agent) Turn(ctx context.Context, task string) (reply string, err error) {
	if a.Pool != nil {
		return a.TurnPool(ctx, task)
	}
	a.turn++
	ts := &turnState{task: task}
	start := time.Now()
	outcome := "replied"
	defer func() {
		rec := trace.Record{Kind: trace.KindTurn, Turn: a.turn, MS: ms(start), Task: task, Reply: reply, Steps: len(ts.steps), Outcome: outcome}
		if err != nil {
			rec.Error, rec.Outcome = err.Error(), "error"
		}
		a.Trace.Add(rec)
		a.conversation = append(a.conversation, Entry{"user", task})
		for _, s := range ts.steps {
			a.conversation = append(a.conversation, Entry{"assistant_" + s.Action, s.Text + " -> " + firstLine(s.Output, 160)})
		}
		a.conversation = append(a.conversation, Entry{"assistant", reply})
	}()
	limit := a.Flow.Limits.Steps
	if limit == 0 {
		limit = 10
	}
	seen := map[string]int{}
	for ts.step = 1; ts.step <= limit; ts.step++ {
		ts.thought = ""
		action, p, err := a.route(ctx, ts)
		if err != nil {
			return "", err
		}
		a.emit("route", action, p)
		act, ok := a.Flow.Actions[action]
		if !ok {
			return "", fmt.Errorf("flow %s has no action %q", a.Flow.Flow, action)
		}
		switch act.Does {
		case "reply":
			reply, err = a.doReply(ctx, ts, act)
			if err == nil {
				a.emit("reply", reply, 0)
			}
			return reply, err
		case "command":
			text, err := a.doCommand(ctx, ts, act)
			if err != nil {
				return "", err
			}
			if seen[text]++; seen[text] >= 2 { // loop guard: the same command twice
				a.emit("note", "repeated command; replying", 0)
				outcome = "loop_guard"
				reply, err = a.doReply(ctx, ts, a.Flow.Actions["reply"])
				return reply, err
			}
		case "edit":
			if err := a.doEdit(ctx, ts, act); err != nil {
				return "", err
			}
		default:
			return "", fmt.Errorf("action %q does %q, which dbox does not know", action, act.Does)
		}
	}
	outcome = "step_limit"
	reply, err = a.doReply(ctx, ts, a.Flow.Actions["reply"])
	return reply, err
}

// route asks the router; an unsure route gets one propose-then-reroute.
func (a *Agent) route(ctx context.Context, ts *turnState) (string, float64, error) {
	out, err := a.ask(ctx, ts, a.Flow.Router, "route", a.views(ts))
	if err != nil {
		return "", 0, err
	}
	o := out["action"]
	if o.Outcome != "unsure" || !a.canHandoff(ts) {
		return fmt.Sprint(o.Value), o.Prob, nil
	}
	cmdAct := a.Flow.Actions["run_command"]
	_, r, err := a.propose(ctx, ts, cmdAct, a.views(ts))
	if err != nil {
		return "", 0, err
	}
	out2, err := a.ask(ctx, ts, a.Flow.Router, "route:after_propose", a.views(ts))
	if err != nil {
		return "", 0, err
	}
	o2 := out2["action"]
	a.handoff(ts, trace.Handoff{Where: "route", Reason: "low_conf", Mode: "think", Template: cmdAct.Think,
		Resolved: o2.Outcome != "unsure", LLMTokens: r.GeneratedTokens, BeforeProb: o.Prob, AfterProb: o2.Prob})
	return fmt.Sprint(o2.Value), o2.Prob, nil
}

// ---- composing text from snippets ----

// Composed is text built from a snippet.
type Composed struct {
	Text        string
	Snippet     string
	Alternative bool // came from a next-best snippet after the pick could not be filled
	Values      map[string]string
	Prov        []trace.Prov
	Probs       map[string]float64
	// OK: the snippet choice was confident and every hole was copied
	// confidently or defaulted - nothing was guessed.
	OK bool
	// FromThought: characters copied out of the LLM's proposal.
	FromThought int
	// Missing names the holes that failed.
	Missing []string
}

// compose picks a snippet and fills it, decision model only.
// recall asks which earlier request (an example of a learned snippet) is
// the same kind of request as the current one. It returns the snippet id,
// or "" when none is, or confidence is below handoff.recall_min_prob.
func (a *Agent) recall(ctx context.Context, ts *turnState, act tmpl.Action, lib *tmpl.Library, v tmpl.Views, exclude map[string]bool) (string, float64, error) {
	if act.Recall == "" {
		return "", 0, nil
	}
	options := map[string]any{}
	owner := map[string]string{}
	n := 0
	for _, s := range lib.Snippets {
		if !s.Learned || s.Hidden || exclude[s.ID] {
			continue
		}
		for i := len(s.Origins) - 1; i >= 0 && i >= len(s.Origins)-4; i-- {
			n++
			k := fmt.Sprintf("request %d", n)
			options[k] = s.Origins[i].Task
			owner[k] = s.ID
		}
	}
	if n == 0 {
		return "", 0, nil
	}
	options["none"] = "No earlier request is of the same kind."
	out, err := a.ask(ctx, ts, act.Recall, "recall:"+lib.Name, v.With("options", options))
	if err != nil {
		return "", 0, err
	}
	o := out["request"]
	k := fmt.Sprint(o.Value)
	min := a.Flow.Handoff.RecallMinProb
	if min == 0 {
		min = 0.5
	}
	if owner[k] == "" || o.Outcome == "unsure" || o.Prob < min {
		return "", o.Prob, nil
	}
	return owner[k], o.Prob, nil
}

func (a *Agent) compose(ctx context.Context, ts *turnState, act tmpl.Action, purpose string, v tmpl.Views, exclude map[string]bool) (*Composed, error) {
	lib := a.T.Library(act.Library, a.Store)
	if lib == nil {
		return nil, fmt.Errorf("no snippet library %q", act.Library)
	}
	options := map[string]any{}
	for _, s := range lib.Snippets {
		if !s.Hidden && !exclude[s.ID] && !s.Learned {
			options[s.ID] = s.When
		}
	}
	v = v.With("purpose", purpose)
	pickID, pickP, pickOK := "", 1.0, true
	var pickProbs map[string]float64
	// learned snippets are reached by recall: is this the same kind of
	// request as one handled before?
	if id, p, err := a.recall(ctx, ts, act, lib, v, exclude); err != nil {
		return nil, err
	} else if id != "" {
		pickID, pickP = id, p
	}
	if pickID == "" && len(options) == 0 {
		return nil, fmt.Errorf("library %s has no snippets left to try", lib.Name)
	}
	v = v.With("options", options)
	if pickID != "" {
	} else if len(options) == 1 {
		for id := range options {
			pickID = id
		}
	} else {
		role := "pick:" + lib.Name
		if ts.thought != "" {
			role += ":after_propose"
		}
		out, err := a.ask(ctx, ts, act.Pick, role, v)
		if err != nil {
			return nil, err
		}
		o := out["snippet"]
		pickID, pickP, pickOK = fmt.Sprint(o.Value), o.Prob, o.Outcome != "unsure"
		pickProbs = o.Probs
		if pickP < a.Flow.Handoff.PickMinProb {
			pickOK = false
		}
	}
	sn, ok := lib.Snippet(pickID)
	if !ok {
		return nil, fmt.Errorf("pick chose %q, not a snippet of %s", pickID, lib.Name)
	}
	a.emit("compose", lib.Name+"/"+sn.ID, pickP)
	if sn.Learned && a.Store != nil {
		a.Store.Record(lib.Name, sn.ID, true, false, false)
	}
	c, err := a.fill(ctx, ts, act, sn, purpose, v)
	if err != nil {
		return nil, err
	}
	c.Probs["pick"] = pickP
	c.OK = c.OK && pickOK
	// ranked search: when the chosen snippet cannot be filled, try the next
	// most likely ones before anyone hands off to the LLM.
	if !c.OK && len(pickProbs) > 1 && a.Flow.Handoff.AltTries >= 0 {
		for _, alt := range ranked(pickProbs, pickID, a.Flow.Handoff.AltMinProb, a.Flow.Handoff.AltTries) {
			asn, ok := lib.Snippet(alt.id)
			if !ok {
				continue
			}
			ac, err := a.fill(ctx, ts, act, asn, purpose, v)
			if err != nil {
				return nil, err
			}
			a.emit("compose", lib.Name+"/"+asn.ID+" (alternative)", alt.p)
			if ac.OK {
				ac.Probs["pick"] = alt.p
				ac.Alternative = true
				return ac, nil
			}
		}
	}
	return c, nil
}

type scored struct {
	id string
	p  float64
}

// ranked lists options other than skip by probability, at least min, at most n.
func ranked(probs map[string]float64, skip string, min float64, n int) []scored {
	if n == 0 {
		n = 2
	}
	if min == 0 {
		min = 0.08
	}
	var out []scored
	for id, p := range probs {
		if id != skip && p >= min {
			out = append(out, scored{id, p})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].p > out[j].p })
	if len(out) > n {
		out = out[:n]
	}
	return out
}

type holeQ struct {
	Name string `json:"name"`
	Ask  string `json:"ask"`
	Type string `json:"type"`
}

// fill fills a snippet's holes: views and defaults directly, the rest by
// span reads (one pass per group of holes sharing sources).
func (a *Agent) fill(ctx context.Context, ts *turnState, act tmpl.Action, sn tmpl.Snippet, purpose string, v tmpl.Views) (*Composed, error) {
	h := a.Flow.Handoff
	c := &Composed{Snippet: sn.ID, Values: map[string]string{}, Probs: map[string]float64{}, OK: true}
	src := map[string]string{}
	groups := map[string][]holeQ{}
	groupFrom := map[string][]string{}
	for _, name := range sn.HoleNames() {
		spec := sn.Holes[name]
		switch spec.Type {
		case "view":
			c.Values[name], src[name] = fmt.Sprint(v[spec.View]), "view"
		case "choose":
			val, p, err := a.choose(ctx, ts, act, sn, name, purpose, v)
			if err != nil {
				return nil, err
			}
			c.Probs[name] = p
			if val == "" {
				c.OK = false
				c.Missing = append(c.Missing, name)
				c.Values[name], src[name] = "", "missing"
			} else {
				c.Values[name], src[name] = val, "choice"
			}
		case "llm":
			c.Values[name], src[name] = "", "llm_pending"
			c.OK = false
			c.Missing = append(c.Missing, name)
		default:
			typ := "text"
			if spec.Type == "number" {
				typ = "number"
			}
			key := strings.Join(spec.From, ",")
			groups[key] = append(groups[key], holeQ{name, spec.Ask, typ})
			groupFrom[key] = spec.From
		}
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		qs := groups[key]
		role := "fill:" + sn.ID
		if ts.thought != "" {
			role += ":after_propose"
		}
		out, err := a.ask(ctx, ts, act.Fill, role, v.With("holes", qs, "src", a.sources(v, groupFrom[key]), "purpose", purpose))
		if err != nil {
			return nil, err
		}
		for _, q := range qs {
			o := out[q.Name]
			spec := sn.Holes[q.Name]
			val, valid := cleanHole(valueString(o.Value), spec)
			c.Probs[q.Name] = o.Prob
			switch {
			case o.Outcome == "ok" && valid && o.Prob >= h.HoleMinSpan:
				c.Values[q.Name], src[q.Name] = val, "copy"
				if o.Path == "/assistant_plan" {
					src[q.Name] = "thought"
					c.FromThought += len(val)
				}
			case o.Outcome == "absent" && spec.Default != "":
				c.Values[q.Name], src[q.Name] = spec.Default, "default"
			default:
				c.OK = false
				c.Missing = append(c.Missing, q.Name)
				switch {
				case valid && val != "":
					c.Values[q.Name], src[q.Name] = val, "copy_weak"
				case spec.Default != "":
					c.Values[q.Name], src[q.Name] = spec.Default, "default"
				default:
					c.Values[q.Name], src[q.Name] = "", "missing"
				}
			}
		}
	}
	if err := a.wholeField(ctx, ts, act, sn, purpose, v, c, src, groupFrom); err != nil {
		return nil, err
	}
	c.Text = sn.Fill(c.Values)
	c.Prov = provenance(sn, c.Values, src)
	return c, nil
}

// cleanHole trims a copied value and checks it fits the hole.
func cleanHole(v string, spec tmpl.Hole) (string, bool) {
	v = strings.TrimSpace(v)
	for _, q := range []string{"`", "\"", "'"} {
		if len(v) >= 2 && strings.HasPrefix(v, q) && strings.HasSuffix(v, q) {
			v = v[len(q) : len(v)-len(q)]
		}
	}
	max := spec.MaxChars
	if max == 0 {
		max = 160
		if spec.Multiline {
			max = 4000
		}
	}
	if v == "" || len(v) > max || (!spec.Multiline && strings.ContainsAny(v, "\n\r")) {
		return v, false
	}
	return v, true
}

func valueString(v any) string {
	switch x := v.(type) {
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case nil:
		return ""
	}
	return fmt.Sprint(v)
}

// provenance attributes every character of the filled snippet.
func provenance(sn tmpl.Snippet, values map[string]string, src map[string]string) []trace.Prov {
	lit := len(sn.Template)
	var holes []trace.Prov
	for _, name := range sn.HoleNames() {
		n := strings.Count(sn.Template, "{"+name+"}")
		lit -= n * (len(name) + 2)
		holes = append(holes, trace.Prov{Source: src[name], Chars: n * len(values[name]), Hole: name})
	}
	return append([]trace.Prov{{Source: "literal", Chars: lit}}, holes...)
}

// verify asks whether text fits; true when the action has no verifier.
func (a *Agent) verify(ctx context.Context, ts *turnState, act tmpl.Action, purpose, text, role string) (bool, float64, error) {
	if act.Verify == "" {
		return true, 1, nil
	}
	out, err := a.ask(ctx, ts, act.Verify, role, a.views(ts).With("purpose", purpose, "draft", text))
	if err != nil {
		return false, 0, err
	}
	o := out["fits"]
	th := a.Flow.Handoff.VerifyYes
	if th == 0 {
		th = 0.5
	}
	return o.Prob >= th, o.Prob, nil
}

// ---- actions ----

const purposeCommand = "the next shell command to run"

// doCommand: decision compose -> verify; else LLM proposes, decision
// re-composes copying from the proposal -> verify; else the proposal itself.
func (a *Agent) doCommand(ctx context.Context, ts *turnState, act tmpl.Action) (string, error) {
	var chosen *Composed
	var chosenP float64
	c1, err := a.compose(ctx, ts, act, purposeCommand, a.views(ts), nil)
	if err != nil {
		return "", err
	}
	var p1 float64
	ok1 := false
	if c1.OK {
		if ok1, p1, err = a.verify(ctx, ts, act, purposeCommand, c1.Text, "verify"); err != nil {
			return "", err
		}
	}
	if ok1 {
		chosen, chosenP = c1, p1
	} else if a.canHandoff(ts) && act.Think != "" {
		reason := "low_conf"
		if c1.OK {
			reason = "verify_fail"
		} else if len(c1.Missing) > 0 {
			reason = "holes:" + strings.Join(c1.Missing, ",")
		}
		prop, r, err := a.propose(ctx, ts, act, a.views(ts))
		if err != nil {
			return "", err
		}
		// think: re-compose with the proposal as a source
		c2, err := a.compose(ctx, ts, act, purposeCommand, a.views(ts), nil)
		if err != nil {
			return "", err
		}
		ok2, p2 := false, 0.0
		if c2.OK {
			if ok2, p2, err = a.verify(ctx, ts, act, purposeCommand, c2.Text, "verify:after_propose"); err != nil {
				return "", err
			}
		}
		if ok2 {
			chosen, chosenP = c2, p2
			a.handoff(ts, trace.Handoff{Where: "command", Reason: reason, Mode: "think", Template: act.Think, Resolved: true,
				CopiedFromLLM: c2.FromThought, LLMTokens: r.GeneratedTokens, BeforeProb: p1, AfterProb: p2})
		} else if prop != "" {
			// write: the proposal itself, verified
			okP, pP, err := a.verify(ctx, ts, act, purposeCommand, prop, "verify:proposal")
			if err != nil {
				return "", err
			}
			lpOK := a.Flow.Handoff.ProposeMinLP == 0 || r.MeanLogProb() >= a.Flow.Handoff.ProposeMinLP
			a.handoff(ts, trace.Handoff{Where: "command", Reason: reason, Mode: "write", Template: act.Think, Resolved: okP && lpOK,
				LLMTokens: r.GeneratedTokens, BeforeProb: p1, AfterProb: pP})
			chosen = &Composed{Text: prop, Snippet: "(llm)", Prov: []trace.Prov{{Source: "llm", Chars: len(prop)}}}
			chosenP = pP
			if !okP && c2.OK && p2 > pP { // the verifier liked the decision model's text better
				chosen, chosenP = c2, p2
			}
		}
	}
	if chosen == nil { // decision-only: best effort
		if c1.Text == "" || len(c1.Missing) > 0 && c1.Values[c1.Missing[0]] == "" {
			code := 1
			msg := fmt.Sprintf("could not compose a command (snippet %s, missing %s)", c1.Snippet, strings.Join(c1.Missing, ", "))
			ts.steps = append(ts.steps, Step{Action: "run_command", Text: "(none)", ExitCode: &code, Output: msg})
			a.Trace.Add(trace.Record{Kind: trace.KindStep, Turn: a.turn, Step: ts.step, Action: "run_command", Snippet: c1.Snippet, Text: "(none)", ExitCode: &code, Output: msg})
			return "(none)", nil
		}
		chosen, chosenP = c1, p1
	}
	a.emit("exec", chosen.Text, chosenP)
	before := a.views(ts)
	secs := a.Flow.Limits.CommandSecs
	if secs == 0 {
		secs = 30
	}
	r, err := a.W.Exec(ctx, chosen.Text, sandbox.ExecOptions{Timeout: time.Duration(secs) * time.Second})
	if err != nil {
		return "", err
	}
	output := r.Stdout + r.Stderr
	if r.TimedOut {
		output += fmt.Sprintf("\n[timed out after %ds]", secs)
	}
	if output == "" {
		output = "(no output)"
	}
	code := r.ExitCode
	ts.steps = append(ts.steps, Step{Action: "run_command", Text: chosen.Text, ExitCode: &code, Output: output})
	if _, err := a.W.Sync(ctx); err != nil {
		a.emit("note", "sync: "+err.Error(), 0)
	}
	a.Trace.Add(trace.Record{Kind: trace.KindStep, Turn: a.turn, Step: ts.step, Action: "run_command", Snippet: chosen.Snippet, Text: chosen.Text,
		Prov: chosen.Prov, ExitCode: &code, Output: output, MS: float64(r.Duration.Milliseconds())})
	if a.Store != nil {
		a.Store.Record(act.Library, chosen.Snippet, false, true, code == 0)
	}
	if chosen.Snippet == "(llm)" && code == 0 && strings.TrimSpace(r.Stdout) != "" {
		a.Grow(ctx, ts, act.Library, purposeCommand, chosen.Text, before)
	}
	return chosen.Text, nil
}

func (a *Agent) doReply(ctx context.Context, ts *turnState, act tmpl.Action) (string, error) {
	c, err := a.compose(ctx, ts, act, "the reply to the user", a.views(ts), nil)
	if err != nil {
		return "", err
	}
	if !c.OK && a.canHandoff(ts) && act.Write != "" {
		text, r, err := a.generate(ctx, ts, act.Write, a.views(ts))
		if err != nil {
			return "", err
		}
		reason := "low_conf"
		if len(c.Missing) > 0 {
			reason = "holes:" + strings.Join(c.Missing, ",")
		}
		a.handoff(ts, trace.Handoff{Where: "reply", Reason: reason, Mode: "write", Template: act.Write, Resolved: text != "", LLMTokens: r.GeneratedTokens, BeforeProb: c.Probs["pick"]})
		text = strings.TrimSpace(text)
		if text != "" {
			c = &Composed{Text: text, Snippet: "(llm)", Prov: []trace.Prov{{Source: "llm", Chars: len(text)}}}
			a.Grow(ctx, ts, act.Library, "the reply to the user", text, a.views(ts))
		}
	}
	if strings.TrimSpace(c.Text) == "" {
		c.Text = "I could not compose a reply."
	}
	a.Trace.Add(trace.Record{Kind: trace.KindStep, Turn: a.turn, Step: ts.step, Action: "reply", Snippet: c.Snippet, Text: c.Text, Prov: c.Prov})
	return c.Text, nil
}

func (a *Agent) doEdit(ctx context.Context, ts *turnState, act tmpl.Action) error {
	fail := func(msg string) error {
		code := 1
		ts.steps = append(ts.steps, Step{Action: "edit_file", Text: "(edit)", ExitCode: &code, Output: msg})
		a.Trace.Add(trace.Record{Kind: trace.KindStep, Turn: a.turn, Step: ts.step, Action: "edit_file", Text: "(edit)", ExitCode: &code, Output: msg})
		a.emit("edit", msg, 0)
		return nil
	}
	// 1. which file
	v := a.views(ts)
	pathOf := func(v tmpl.Views, role string) (tmpl.Outcome, error) {
		out, err := a.ask(ctx, ts, "edit_path", role, v.With("src", a.sources(v, []string{"task", "outputs", "earlier_conversation", "project_files"})))
		return out["path"], err
	}
	o, err := pathOf(v, "edit_path")
	if err != nil {
		return err
	}
	if o.Outcome != "ok" && a.canHandoff(ts) && act.Think != "" {
		_, r, err := a.propose(ctx, ts, a.Flow.Actions["run_command"], v)
		if err != nil {
			return err
		}
		o2, err := pathOf(a.views(ts), "edit_path:after_propose")
		if err != nil {
			return err
		}
		copied := 0
		if o2.Path == "/assistant_plan" && o2.Outcome == "ok" {
			copied = len(valueString(o2.Value))
		}
		a.handoff(ts, trace.Handoff{Where: "edit_path", Reason: o.Outcome, Mode: "think", Template: act.Think, Resolved: o2.Outcome == "ok",
			CopiedFromLLM: copied, LLMTokens: r.GeneratedTokens, BeforeProb: o.Prob, AfterProb: o2.Prob})
		if o2.Outcome != "absent" {
			o = o2
		}
	}
	path, _ := cleanHole(valueString(o.Value), tmpl.Hole{})
	path = strings.TrimPrefix(path, "./")
	if path == "" {
		return fail("edit: could not tell which file to edit")
	}
	content, err := a.W.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fail("edit: no such file: " + path)
	} else if err != nil {
		return fail("edit: " + err.Error())
	}
	text := string(content)
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	fv := a.views(ts).With("file_path", path)

	// 2. which line: chunk x line choice (exp E1)
	line, lp, err := a.locate(ctx, ts, act, fv, lines)
	if err != nil {
		return err
	}
	if line == 0 {
		return fail("edit: could not locate the line to change in " + path)
	}
	target := lines[line-1]
	fv = fv.With("target_line", fmt.Sprintf("%d| %s", line, target), "line_to_change", target)

	// 3. which kind of edit
	c, err := a.compose(ctx, ts, act, "a change to "+path, fv, nil)
	if err != nil {
		return err
	}
	var newLines []string
	var prov []trace.Prov
	snippet := c.Snippet
	first, last := line, line
	if c.Snippet == "replace_text" && c.OK && strings.Contains(target, c.Values["old"]) {
		newLines = []string{strings.Replace(target, c.Values["old"], c.Values["new"], 1)}
		prov = c.Prov
	} else {
		snippet = "rewrite_block"
		// 4. the block's end (decision), then the LLM rewrites it
		opts := map[string]any{}
		keys := map[string]int{}
		for i := line; i <= min(line+11, len(lines)); i++ {
			k := fmt.Sprintf("line %d", i)
			opts[k] = strings.TrimSpace(lines[i-1])
			if i == line {
				opts[k] = "(only this line) " + opts[k].(string)
			}
			keys[k] = i
		}
		out, err := a.ask(ctx, ts, "locate_end", "locate_end", fv.With("options", opts, "first_line", fmt.Sprintf("line %d: %s", line, strings.TrimSpace(target))))
		if err != nil {
			return err
		}
		if k := keys[fmt.Sprint(out["last"].Value)]; k >= line {
			last = k
		}
		if !a.canHandoff(ts) {
			return fail("edit: writing new code needs the LLM (handoff disabled or used up)")
		}
		block := strings.Join(lines[first-1:last], "\n")
		ctxLo, ctxHi := max(first-8, 1), min(last+4, len(lines))
		around := tmpl.Funcs["numbered"].(func(string) string)(strings.Join(lines, "\n"))
		around = strings.Join(strings.Split(around, "\n")[ctxLo-1:ctxHi], "\n")
		w, r, err := a.generate(ctx, ts, act.Write, fv.With("file", map[string]any{"path": path}, "block", block, "block_first", first, "block_last", last, "around", around))
		if err != nil {
			return err
		}
		w = strings.Trim(w, "\n")
		a.handoff(ts, trace.Handoff{Where: "block", Reason: "needs_new_text", Mode: "write", Template: act.Write, Resolved: w != "", LLMTokens: r.GeneratedTokens, BeforeProb: lp})
		if w == "" {
			return fail("edit: the LLM wrote no replacement")
		}
		newLines = strings.Split(w, "\n")
		prov = []trace.Prov{{Source: "llm", Chars: len(w)}}
	}
	nl := append(append(append([]string{}, lines[:first-1]...), newLines...), lines[last:]...)
	newText := strings.Join(nl, "\n")
	if strings.HasSuffix(text, "\n") {
		newText += "\n"
	}
	if newText == text {
		return fail("edit: the change left " + path + " as it was")
	}
	if err := a.W.WriteFile(ctx, path, []byte(newText)); err != nil {
		return err
	}
	diff := sandbox.UnifiedDiff(path, text, newText, false, false)
	code := 0
	ts.steps = append(ts.steps, Step{Action: "edit_file", Text: "edit " + path, ExitCode: &code, Output: diff})
	a.Trace.Add(trace.Record{Kind: trace.KindStep, Turn: a.turn, Step: ts.step, Action: "edit_file", Snippet: snippet, Text: "edit " + path, Prov: prov, ExitCode: &code, Output: diff})
	a.emit("edit", path, 0)
	return nil
}

// locate finds the line to change: a choice over the file's lines when it is
// short, else a choice over blocks of 8 lines then over the block's lines
// (the chunk x multiplier + remainder decomposition). An unsure answer gets
// one propose-then-relocate.
func (a *Agent) locate(ctx context.Context, ts *turnState, act tmpl.Action, v tmpl.Views, lines []string) (int, float64, error) {
	const direct, chunk = 120, 8
	lineOpts := func(lo, hi int) (map[string]any, map[string]int) {
		opts, keys := map[string]any{}, map[string]int{}
		for i := lo; i < hi; i++ {
			if t := strings.TrimSpace(lines[i]); t != "" {
				k := fmt.Sprintf("line %d", i+1)
				opts[k], keys[k] = t, i+1
			}
		}
		return opts, keys
	}
	try := func(v tmpl.Views, suffix string) (int, float64, bool, error) {
		lo, hi, p1 := 0, len(lines), 1.0
		if len(lines) > direct {
			opts, keys := map[string]any{}, map[string]int{}
			for s := 0; s < len(lines); s += chunk {
				e := min(s+chunk, len(lines))
				var parts []string
				for _, l := range lines[s:e] {
					if t := strings.TrimSpace(l); t != "" {
						parts = append(parts, t)
					}
				}
				if len(parts) > 0 {
					k := fmt.Sprintf("lines %d-%d", s+1, e)
					opts[k], keys[k] = strings.Join(parts, " ⏎ "), s
				}
			}
			out, err := a.ask(ctx, ts, "locate_chunk", "locate_chunk"+suffix, v.With("options", opts))
			if err != nil {
				return 0, 0, false, err
			}
			o := out["chunk"]
			lo = keys[fmt.Sprint(o.Value)]
			hi, p1 = min(lo+chunk, len(lines)), o.Prob
		}
		opts, keys := lineOpts(lo, hi)
		if len(opts) == 0 {
			return 0, 0, false, nil
		}
		out, err := a.ask(ctx, ts, act.Locate, "locate_line"+suffix, v.With("options", opts))
		if err != nil {
			return 0, 0, false, err
		}
		o := out["line"]
		p := p1 * o.Prob
		return keys[fmt.Sprint(o.Value)], p, o.Outcome != "unsure" && p >= a.Flow.Handoff.LocateMinProb, nil
	}
	line, p, ok, err := try(v, "")
	if err != nil || ok || !a.canHandoff(ts) || act.Think == "" {
		return line, p, err
	}
	_, r, err := a.propose(ctx, ts, a.Flow.Actions["run_command"], v)
	if err != nil {
		return 0, 0, err
	}
	line2, p2, ok2, err := try(v.With("thought", ts.thought), ":after_propose")
	if err != nil {
		return 0, 0, err
	}
	a.handoff(ts, trace.Handoff{Where: "locate", Reason: "low_conf", Mode: "think", Template: act.Think, Resolved: ok2, LLMTokens: r.GeneratedTokens, BeforeProb: p, AfterProb: p2})
	if p2 > p {
		return line2, p2, nil
	}
	return line, p, nil
}

func toInt(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(x))
		return n
	}
	return 0
}

func firstLine(s string, n int) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i] + " …"
	}
	if len(s) > n {
		s = s[:n] + "…"
	}
	return s
}

// Conversation returns the conversation so far.
func (a *Agent) Conversation() []Entry { return a.conversation }

// Reset forgets the conversation.
func (a *Agent) Reset() { a.conversation = nil }

// ListFiles fills Files from the workspace (excluding hidden paths).
func (a *Agent) ListFiles(ctx context.Context, max int) {
	r, err := a.W.Exec(ctx, "find . -type f | grep -v '/\\.' | sed 's#^\\./##' | sort | head -"+strconv.Itoa(max), sandbox.ExecOptions{})
	if err != nil || r.ExitCode != 0 {
		return
	}
	a.Files = nil
	for _, l := range strings.Split(strings.TrimSpace(r.Stdout), "\n") {
		if l != "" {
			a.Files = append(a.Files, l)
		}
	}
}
