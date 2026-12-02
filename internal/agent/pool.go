package agent

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/xen0bit/dbox/internal/llm"
	"github.com/xen0bit/dbox/internal/sandbox"
	"github.com/xen0bit/dbox/internal/trace"
)

// Pool is the second architecture ("propose many, decide one"). The LLM
// runs its own agent loop (prompt `act`: a tool call is a move, plain text is
// its answer); the decision model can take over any of three decisions:
//
//	Select: which of K sampled commands runs next   (greedy | vote | decide)
//	Stop:   whether to stop and answer              (llm | decide | either | choice | limit)
//	Reply:  which candidate reply is given          (greedy | decide)
//
// With everything on greedy/llm it is the LLM-alone baseline; each knob
// measures one decision-model role against it.
type Pool struct {
	K        int      // samples per prompt per step (sample 0 is greedy)
	Prompts  []string // name[:run|:answer|:mixed] (default act:mixed)
	Select   string
	Stop     string
	StopAt   float64 // pool_stop P(done) threshold (default 0.5)
	Reply    string
	Write    string  // LLM template that writes a reply when none was proposed (default write_reply)
	Next     string  // node: choice over moves (default pool_next)
	Answer   string  // node: choice over replies (default pool_answer)
	StopNode string  // node: noul done? (default pool_stop)
	Check    string  // node: noul is the LLM's answer supported? (default pool_check)
	CheckAt  float64 // below this P(supported) the answer is sent back (Stop=verify)
	Retries  int     // how many times an answer may be sent back (default 2)
	Seed     int     // added to every sample's seed (noise runs)
	Probe    bool    // try each edit candidate, run a check, undo; the picker sees the results
	Snippets bool    // add the decision-only composition as a command candidate
	Extract  bool    // add output lines as reply candidates (Reply=decide)
}

type poolCand struct {
	text   string
	source string // prompt name, "snippet", "output"
	n      int    // how many samples proposed it (votes)
	snip   string
	greedy bool // proposed by sample 0
	edit   *editCall
	probe  string // what the check printed with this edit applied
}

// editCall is an edit_file tool call.
type editCall struct {
	Path, Old, New string
	call           string // the tool call as the LLM wrote it (for the transcript)
}

const answerKey = "(stop running commands and answer the user now)"

func (p *Pool) defaults() {
	if p.K == 0 {
		p.K = 1
	}
	if len(p.Prompts) == 0 {
		p.Prompts = []string{"act:mixed"}
	}
	def := func(s *string, v string) {
		if *s == "" {
			*s = v
		}
	}
	def(&p.Select, "greedy")
	def(&p.Stop, "llm")
	def(&p.Reply, "greedy")
	def(&p.Write, "write_reply")
	def(&p.Next, "pool_next")
	def(&p.Answer, "pool_answer")
	def(&p.StopNode, "pool_stop")
	def(&p.Check, "pool_check")
	if p.CheckAt == 0 {
		p.CheckAt = 0.5
	}
	if p.Retries == 0 {
		p.Retries = 2
	}
	if p.StopAt == 0 {
		p.StopAt = 0.5
	}
}

// TurnPool runs one request with the pool architecture.
func (a *Agent) TurnPool(ctx context.Context, task string) (reply string, err error) {
	p := a.Pool
	p.defaults()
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
	ran := map[string]bool{}
	retries := 0
	var answers []*poolCand // every answer proposed in this turn, latest first
	var final []*poolCand   // answers proposed at the step that stopped
	for ts.step = 1; ts.step <= limit; ts.step++ {
		cmds, ans, err := a.poolCandidates(ctx, ts, p)
		if err != nil {
			return "", err
		}
		answers = append(append([]*poolCand{}, ans...), answers...)
		var fresh []*poolCand
		for _, c := range cmds {
			if !ran[c.text] {
				fresh = append(fresh, c)
			}
		}
		llmStop := false // the LLM's own move is to answer
		switch p.Select {
		case "vote":
			na, nc := 0, 0
			for _, c := range ans {
				na += c.n
			}
			for _, c := range cmds {
				nc += c.n
			}
			llmStop = na > nc
		default:
			for _, c := range ans {
				llmStop = llmStop || c.greedy
			}
		}
		stop := len(fresh) == 0
		var stopP float64
		if !stop {
			switch p.Stop {
			case "llm":
				stop = llmStop
			case "verify":
				stop = llmStop
				if stop && retries < p.Retries {
					var draft string
					for _, c := range ans {
						if c.greedy || draft == "" {
							draft = c.text
						}
					}
					out, err := a.ask(ctx, ts, p.Check, "pool:check", a.views(ts).With("draft", draft))
					if err != nil {
						return "", err
					}
					if pr := out["supported"].Prob; pr < p.CheckAt {
						retries++
						a.emit("check", fmt.Sprintf("answer sent back (P(supported)=%.2f)", pr), pr)
						ts.steps = append(ts.steps, Step{Action: "run_command", Text: "echo review", ExitCode: new(int),
							Output: "review\nA reviewer could not confirm this reply from the outputs above: " + clip(draft, 6, 400) +
								"\nCheck the facts with a command (or finish the change) before answering again."})
						a.Trace.Add(trace.Record{Kind: trace.KindStep, Turn: a.turn, Step: ts.step, Action: "review", Text: draft, Output: fmt.Sprintf("%.3f", pr)})
						continue
					}
				}
			case "limit":
			case "decide", "either":
				if len(ts.steps) > 0 {
					out, err := a.ask(ctx, ts, p.StopNode, "pool:stop", a.views(ts))
					if err != nil {
						return "", err
					}
					stopP = out["done"].Prob
					stop = stopP > p.StopAt
				}
				if p.Stop == "either" {
					stop = stop || llmStop
				}
			}
		}
		if stop {
			final = ans
			a.emit("route", "reply", stopP)
			break
		}
		var move *poolCand
		prob := 1.0
		switch p.Select {
		case "decide":
			move, prob, err = a.poolNext(ctx, ts, p, fresh, p.Stop == "choice" && len(ts.steps) > 0)
			if err != nil {
				return "", err
			}
		case "vote":
			move = fresh[0]
			for _, c := range fresh {
				if c.n > move.n {
					move = c
				}
			}
		default:
			move = fresh[0]
			for _, c := range fresh {
				if c.greedy {
					move = c
					break
				}
			}
		}
		if move == nil { // the choice picked "answer now"
			final = ans
			a.emit("route", "reply", prob)
			break
		}
		a.emit("route", "run_command", prob)
		ran[move.text] = true
		if err := a.poolRun(ctx, ts, move, prob); err != nil {
			return "", err
		}
	}
	if ts.step > limit {
		outcome = "step_limit"
	}
	reply, err = a.poolReply(ctx, ts, p, final, answers)
	if err == nil {
		a.emit("reply", reply, 0)
	}
	return reply, err
}

// poolCandidates samples every prompt K times.
func (a *Agent) poolCandidates(ctx context.Context, ts *turnState, p *Pool) (cmds, answers []*poolCand, err error) {
	byText := map[string]*poolCand{}
	add := func(list *[]*poolCand, text, source, snip string, greedy bool) *poolCand {
		text = strings.TrimSpace(text)
		if text == "" {
			return nil
		}
		if c, ok := byText[text]; ok {
			c.n++
			c.greedy = c.greedy || greedy
			return c
		}
		c := &poolCand{text: text, source: source, n: 1, snip: snip, greedy: greedy}
		byText[text] = c
		*list = append(*list, c)
		return c
	}
	if a.G != nil && !a.Flow.Handoff.Disabled {
		for _, spec := range p.Prompts {
			name, mode := spec, ""
			if i := strings.LastIndex(spec, ":"); i >= 0 {
				switch spec[i+1:] {
				case "run", "answer", "mixed":
					name, mode = spec[:i], spec[i+1:]
				}
			}
			if mode == "answer" && len(ts.steps) == 0 {
				continue
			}
			for k := 0; k < p.K; k++ {
				if name == "native" || strings.HasPrefix(name, "native@") { // the model's own chat template + tool calling; native@URL: another server
					var g llm.Generator = a.G
					if u, ok := strings.CutPrefix(name, "native@"); ok {
						g = &llm.Client{URL: u}
					}
					cmd, ans, err := a.nativeAct(ctx, ts, g, k, p.Seed)
					if err != nil {
						return nil, nil, err
					}
					if cmd != "" {
						add(&cmds, cmd, name, "(llm)", k == 0)
					} else if ans != "" && len(ts.steps) > 0 || ans != "" && mode != "run" {
						add(&answers, ans, name, "(llm)", k == 0)
					}
					continue
				}
				text, err := a.sample(ctx, ts, name, k, p.Seed)
				if err != nil {
					return nil, nil, err
				}
				if e := parseEdit(text); e != nil && mode != "answer" {
					if c := add(&cmds, e.display(), name, "(llm)", k == 0); c != nil {
						c.edit = e
					}
					continue
				}
				if cmd := shimTool(text); cmd != "" && mode != "answer" {
					add(&cmds, cmd, name, "(llm)", k == 0)
					continue
				}
				kind, body := parseMove(text)
				switch mode {
				case "run":
					kind, body = "run", strings.TrimSpace(stripToolCall(text))
				case "answer":
					kind, body = "answer", strings.TrimSpace(text)
				case "mixed":
					if kind == "" {
						kind, body = "answer", strings.TrimSpace(strings.ReplaceAll(text, "<think></think>", ""))
					}
				}
				switch kind {
				case "run":
					add(&cmds, body, name, "(llm)", k == 0)
				case "answer":
					add(&answers, body, name, "(llm)", k == 0)
				}
			}
		}
	}
	if p.Snippets || a.G == nil {
		act := a.Flow.Actions["run_command"]
		c, err := a.compose(ctx, ts, act, purposeCommand, a.views(ts), nil)
		if err != nil {
			return nil, nil, err
		}
		if c.Text != "" && (c.OK || a.G == nil) {
			add(&cmds, c.Text, "snippet", c.Snippet, a.G == nil)
		}
	}
	return cmds, answers, nil
}

// stripToolCall returns the command of a native tool call (LFM3's
// <parameter=command>), or the text itself.
func stripToolCall(s string) string {
	if i := strings.Index(s, "<parameter=command>"); i >= 0 {
		s = s[i+len("<parameter=command>"):]
		if j := strings.Index(s, "</parameter>"); j >= 0 {
			s = s[:j]
		}
	}
	return strings.TrimSpace(s)
}

// parseMove reads `RUN: x` / `ANSWER: x` (tolerating code fences and a
// bare command).
func parseMove(s string) (string, string) {
	s = strings.TrimSpace(s)
	if strings.Contains(s, "<parameter=command>") {
		return "run", strings.TrimSpace(stripToolCall(s))
	}
	s = strings.TrimPrefix(s, "```")
	s = strings.TrimSpace(strings.TrimPrefix(s, "sh"))
	up := strings.ToUpper(s)
	switch {
	case strings.HasPrefix(up, "RUN:"):
		cmd := strings.TrimSpace(s[4:])
		cmd = strings.TrimSpace(strings.Trim(cmd, "`"))
		return "run", cmd
	case strings.HasPrefix(up, "ANSWER:"):
		return "answer", strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s[7:]), "```"))
	}
	return "", ""
}

// sample renders an LLM template and draws sample k (k=0 greedy).
func (a *Agent) sample(ctx context.Context, ts *turnState, name string, k, seed int) (string, error) {
	l, err := a.llmT(name)
	if err != nil {
		return "", err
	}
	v := a.views(ts)
	prompt, err := l.Render(v)
	if err != nil {
		return "", err
	}
	g, err := a.T.Grammar(l.Grammar)
	if err != nil {
		return "", err
	}
	temp := l.Temperature
	if k > 0 && temp == 0 {
		temp = 0.8
	}
	t := time.Now()
	r, err := a.G.Complete(ctx, llm.Request{Prompt: prompt, Grammar: g, MaxTokens: l.MaxTokens, Temperature: temp, Seed: k + seed, Stop: l.Stop, CachePrompt: true, TopP: 0.95})
	if err != nil {
		return "", fmt.Errorf("%s: %w", l.ID(), err)
	}
	text := strings.TrimSpace(r.Text)
	if l.Prefill != "" {
		text = strings.TrimSpace(l.Prefill) + text
	}
	a.Trace.Add(trace.Record{Kind: trace.KindLLM, Turn: a.turn, Step: ts.step, MS: ms(t), Template: l.ID(), DefHash: l.DefHash,
		Prompt: prompt, Text: text, GenTokens: r.GeneratedTokens, Tokens: r.PromptTokens, Role: fmt.Sprintf("sample:%d", k)})
	return text, nil
}

// poolNext asks the decision model for the next move; nil means answer.
func (a *Agent) poolNext(ctx context.Context, ts *turnState, p *Pool, cands []*poolCand, canAnswer bool) (*poolCand, float64, error) {
	if len(cands) == 1 && !canAnswer {
		return cands[0], 1, nil
	}
	if p.Probe {
		if err := a.probeEdits(ctx, ts, cands); err != nil {
			return nil, 0, err
		}
	}
	options := map[string]any{}
	keyOf := map[string]*poolCand{}
	for _, c := range cands {
		key := trimKey(c.text)
		if c.probe != "" {
			key += "\n[result of checking this edit: " + c.probe + "]"
		}
		k := uniqueKey(key, keyOf)
		keyOf[k] = c
		options[k] = nil
	}
	if canAnswer {
		options[answerKey] = nil
	}
	out, err := a.ask(ctx, ts, p.Next, "pool:next", a.views(ts).With("options", options))
	if err != nil {
		return nil, 0, err
	}
	o := out["next"]
	ch := fmt.Sprint(o.Value)
	if ch == answerKey {
		return nil, o.Prob, nil
	}
	c := keyOf[ch]
	if c == nil {
		return nil, 0, fmt.Errorf("pool_next chose %q, not an option", ch)
	}
	return c, o.Prob, nil
}

// trimKey shortens a long candidate for use as a choice option, keeping its
// head and tail (edit commands often differ only at the end).
func trimKey(s string) string {
	if len(s) > 400 {
		return s[:200] + " … " + s[len(s)-180:]
	}
	return s
}

// uniqueKey makes k distinct from the keys already used.
func uniqueKey[V any](k string, used map[string]V) string {
	for i := 2; ; i++ {
		if _, ok := used[k]; !ok {
			return k
		}
		k = fmt.Sprintf("%s (variant %d)", k, i)
	}
}

func (a *Agent) poolRun(ctx context.Context, ts *turnState, c *poolCand, prob float64) error {
	a.emit("exec", c.text, prob)
	if c.edit != nil {
		output, code := a.applyEdit(ctx, c.edit)
		ts.steps = append(ts.steps, Step{Action: "edit_file", Text: c.text, Call: c.edit.call, ExitCode: &code, Output: output})
		a.Trace.Add(trace.Record{Kind: trace.KindStep, Turn: a.turn, Step: ts.step, Action: "edit_file", Snippet: c.snip, Text: c.text,
			Prov: []trace.Prov{{Source: "llm", Chars: len(c.edit.New)}}, ExitCode: &code, Output: output})
		return nil
	}
	secs := a.Flow.Limits.CommandSecs
	if secs == 0 {
		secs = 30
	}
	r, err := a.W.Exec(ctx, c.text, sandbox.ExecOptions{Timeout: time.Duration(secs) * time.Second})
	if err != nil {
		return err
	}
	output := r.Stdout + r.Stderr
	if r.TimedOut {
		output += fmt.Sprintf("\n[timed out after %ds]", secs)
	}
	if output == "" {
		output = "(no output)"
	}
	code := r.ExitCode
	ts.steps = append(ts.steps, Step{Action: "run_command", Text: c.text, ExitCode: &code, Output: output})
	if _, err := a.W.Sync(ctx); err != nil {
		a.emit("note", "sync: "+err.Error(), 0)
	}
	src := "llm"
	if c.source == "snippet" {
		src = "literal"
	}
	a.Trace.Add(trace.Record{Kind: trace.KindStep, Turn: a.turn, Step: ts.step, Action: "run_command", Snippet: c.snip, Text: c.text,
		Prov: []trace.Prov{{Source: src, Chars: len(c.text)}}, ExitCode: &code, Output: output, MS: float64(r.Duration.Milliseconds())})
	return nil
}

// poolReply gives the reply: the LLM's answer from the stopping step
// (greedy), or the decision model's choice among every answer proposed and
// lines cut from the outputs (decide). When the stop came without an answer
// the Write template drafts K.
func (a *Agent) poolReply(ctx context.Context, ts *turnState, p *Pool, final, earlier []*poolCand) (string, error) {
	if len(final) == 0 && a.G != nil && !a.Flow.Handoff.Disabled {
		_, ans, err := a.poolCandidates(ctx, ts, &Pool{K: p.K, Prompts: []string{p.Write + ":answer"}})
		if err != nil {
			return "", err
		}
		final = ans
	}
	if p.Reply != "decide" {
		for _, c := range final {
			if c.greedy {
				return a.poolSay(ts, c, 1), nil
			}
		}
		if len(final) > 0 {
			return a.poolSay(ts, final[0], 1), nil
		}
	}
	var cands []*poolCand
	seen := map[string]bool{}
	add := func(c *poolCand) {
		if c.text == "" || seen[c.text] {
			return
		}
		seen[c.text] = true
		cands = append(cands, c)
	}
	for _, c := range final {
		add(c)
	}
	for _, c := range earlier {
		add(c)
	}
	if p.Extract || a.G == nil {
		for i := len(ts.steps) - 1; i >= 0 && i >= len(ts.steps)-2; i-- {
			out := strings.TrimSpace(ts.steps[i].Output)
			if out == "" || out == "(no output)" {
				continue
			}
			lines := strings.Split(out, "\n")
			if len(lines) <= 3 && len(out) <= 300 {
				add(&poolCand{text: out, source: "output"})
			}
			for j, l := range lines {
				if j >= 40 {
					break
				}
				if l = strings.TrimSpace(l); l != "" && len(l) <= 200 {
					add(&poolCand{text: l, source: "output"})
				}
			}
		}
	}
	if len(cands) == 0 {
		return a.doReply(ctx, ts, a.Flow.Actions["reply"])
	}
	if len(cands) == 1 {
		return a.poolSay(ts, cands[0], 1), nil
	}
	options := map[string]any{}
	keyOf := map[string]*poolCand{}
	for _, c := range cands {
		k := trimKey(c.text)
		if _, dup := keyOf[k]; dup || len(options) >= 60 {
			continue
		}
		keyOf[k] = c
		options[k] = nil
	}
	// the reply choice sees only the last steps: a long transcript plus many
	// options overflowed d1's GPU memory (heldout4, 2026-12-02)
	v := a.views(ts)
	if st, ok := v["steps"].([]Step); ok && len(st) > 3 {
		v["steps"] = st[len(st)-3:]
	}
	out, err := a.ask(ctx, ts, p.Answer, "pool:answer", v.With("options", options))
	if err != nil {
		return "", err
	}
	o := out["answer"]
	chosen := keyOf[fmt.Sprint(o.Value)]
	if chosen == nil {
		chosen = cands[0]
	}
	return a.poolSay(ts, chosen, o.Prob), nil
}

func (a *Agent) poolSay(ts *turnState, c *poolCand, prob float64) string {
	src := "llm"
	if c.source == "output" {
		src = "copy"
	}
	a.Trace.Add(trace.Record{Kind: trace.KindStep, Turn: a.turn, Step: ts.step, Action: "reply", Snippet: c.source, Text: c.text,
		Prov: []trace.Prov{{Source: src, Chars: len(c.text)}}})
	a.emit("answer", c.source, prob)
	return c.text
}

// nativeAct asks the generator for one move through its native tool-calling
// chat endpoint. The system prompt is the act template's first message.
func (a *Agent) nativeAct(ctx context.Context, ts *turnState, g llm.Generator, k, seed int) (string, string, error) {
	c, ok := g.(interface {
		Act(ctx context.Context, system, task string, steps []llm.ToolStep, temperature float64, seed, maxTokens int) (string, string, int, error)
	})
	if !ok {
		return "", "", fmt.Errorf("prompt native: the generator has no chat endpoint")
	}
	v := a.views(ts)
	system := "You are a coding assistant working in the user's project, the current directory /work, inside a Linux sandbox: busybox sh, ripgrep (rg), python3, no network, no git, no pip. Use run_command to look at files, search, run programs and change files (sed -i, python3). When the outputs answer the request, or the requested change is made, reply to the user briefly, without a tool call."
	if len(a.Files) > 0 {
		system += "\nProject files:\n" + strings.Join(a.Files, "\n")
	}
	var steps []llm.ToolStep
	for _, s := range v["steps"].([]Step) {
		steps = append(steps, llm.ToolStep{Command: s.Text, Output: s.Output})
	}
	temp := 0.0
	if k > 0 {
		temp = 0.8
	}
	t := time.Now()
	cmd, ans, n, err := c.Act(ctx, system, ts.task, steps, temp, k+seed, 400)
	if err != nil {
		return "", "", err
	}
	text := ans
	if cmd != "" {
		text = "RUN: " + cmd
	}
	a.Trace.Add(trace.Record{Kind: trace.KindLLM, Turn: a.turn, Step: ts.step, MS: ms(t), Template: "native", Text: text, GenTokens: n, Role: fmt.Sprintf("sample:%d", k)})
	return cmd, ans, nil
}

// toolParams reads LFM3's native tool call: <function=NAME> then
// <parameter=K>\nV\n</parameter> blocks.
func toolParams(s string) (string, map[string]string, bool) {
	i := strings.Index(s, "<function=")
	if i < 0 {
		return "", nil, false
	}
	rest := s[i+len("<function="):]
	j := strings.Index(rest, ">")
	if j < 0 {
		return "", nil, false
	}
	name := rest[:j]
	rest = rest[j+1:]
	params := map[string]string{}
	for {
		k := strings.Index(rest, "<parameter=")
		if k < 0 {
			break
		}
		rest = rest[k+len("<parameter="):]
		e := strings.Index(rest, ">")
		if e < 0 {
			break
		}
		key := rest[:e]
		rest = rest[e+1:]
		end := strings.Index(rest, "</parameter>")
		val := rest
		if end >= 0 {
			val, rest = rest[:end], rest[end+len("</parameter>"):]
		} else {
			rest = ""
		}
		// the format puts the value on its own lines
		val = strings.TrimPrefix(val, "\n")
		val = strings.TrimSuffix(val, "\n")
		params[key] = val
		if end < 0 {
			break
		}
	}
	return name, params, true
}

// parseEdit returns the edit_file call in an LLM reply, if any.
func parseEdit(s string) *editCall {
	name, ps, ok := toolParams(s)
	if !ok || name != "edit_file" || ps["path"] == "" {
		return nil
	}
	e := &editCall{Path: strings.TrimSpace(ps["path"]), Old: ps["old"], New: ps["new"]}
	e.call = "<function=edit_file>\n<parameter=path>\n" + e.Path + "\n</parameter>\n<parameter=old>\n" + e.Old +
		"\n</parameter>\n<parameter=new>\n" + e.New + "\n</parameter>\n</function>"
	return e
}

// display is how an edit appears to the decision model and in traces.
func (e *editCall) display() string {
	if e.Old == "" {
		return "edit_file " + e.Path + " (write the whole file):\n" + e.New
	}
	return "edit_file " + e.Path + "\nreplace:\n" + e.Old + "\nwith:\n" + e.New
}

// applyEdit performs an edit_file call on the edit buffer (and the guest).
func (a *Agent) applyEdit(ctx context.Context, e *editCall) (string, int) {
	path := relPath(e.Path)
	var data string
	if e.Old == "" {
		data = e.New
		if !strings.HasSuffix(data, "\n") {
			data += "\n"
		}
	} else {
		b, err := a.W.ReadFile(path)
		if err != nil {
			return fmt.Sprintf("error: cannot read %s: %v", path, err), 1
		}
		cur := string(b)
		switch n := strings.Count(cur, e.Old); {
		case n == 0:
			// tolerate a difference in trailing whitespace per line
			if alt := matchLoose(cur, e.Old); alt != "" {
				e.Old = alt
			} else {
				return fmt.Sprintf("error: old text not found in %s (copy it exactly, with indentation; read the file again first)", path), 1
			}
		case n > 1:
			return fmt.Sprintf("error: old text appears %d times in %s; include more surrounding lines", n, path), 1
		}
		data = strings.Replace(cur, e.Old, e.New, 1)
	}
	before, _ := a.W.ReadFile(path)
	if err := a.W.WriteFile(ctx, path, []byte(data)); err != nil {
		return "error: " + err.Error(), 1
	}
	d := sandbox.UnifiedDiff(path, string(before), data, before == nil, false)
	return "edited " + path + "\n" + clip(d, 30, 2000), 0
}

// matchLoose finds old in cur ignoring trailing spaces on each line; it
// returns the exact text of cur that matched, or "".
func matchLoose(cur, old string) string {
	norm := func(s string) []string {
		ls := strings.Split(s, "\n")
		for i := range ls {
			ls[i] = strings.TrimRight(ls[i], " \t")
		}
		return ls
	}
	cl, ol := strings.Split(cur, "\n"), norm(strings.Trim(old, "\n"))
	cn := norm(cur)
	if len(ol) == 0 {
		return ""
	}
	found := ""
	for i := 0; i+len(ol) <= len(cn); i++ {
		ok := true
		for j := range ol {
			if cn[i+j] != ol[j] {
				ok = false
				break
			}
		}
		if ok {
			if found != "" {
				return "" // ambiguous
			}
			found = strings.Join(cl[i:i+len(ol)], "\n")
		}
	}
	return found
}

// shimTool maps tools the LLM invents (it was trained with richer tool sets)
// onto shell commands: read_file -> cat -n, list_dir -> ls, grep/search -> rg.
// Returns "" for run_command, edit_file and plain text.
func shimTool(s string) string {
	name, ps, ok := toolParams(s)
	if !ok {
		return ""
	}
	q := func(v string) string { return "'" + strings.ReplaceAll(strings.TrimSpace(v), "'", `'\''`) + "'" }
	path := ps["path"]
	if path == "" {
		path = ps["file"]
	}
	if path == "" {
		path = ps["file_path"]
	}
	switch name {
	case "run_command", "edit_file":
		return ""
	case "read_file", "view_file", "open_file", "cat", "view", "read":
		if path != "" {
			return "cat -n " + q(path)
		}
	case "list_dir", "list_files", "ls", "list_directory":
		if path == "" {
			path = "."
		}
		return "ls -la " + q(path)
	case "grep", "search", "search_files", "rg", "find_in_files":
		pat := ps["pattern"]
		if pat == "" {
			pat = ps["query"]
		}
		if pat != "" {
			if path == "" {
				path = "."
			}
			return "rg -n " + q(pat) + " " + q(path)
		}
	}
	if c := ps["command"]; c != "" { // an unknown tool that still carries a command
		return strings.TrimSpace(c)
	}
	return ""
}

// probeEdits applies each edit candidate in turn, runs a check, records a
// short result on the candidate and restores the file. Only worth it when
// there is a choice to make (two or more candidates, one an edit).
func (a *Agent) probeEdits(ctx context.Context, ts *turnState, cands []*poolCand) error {
	nEdit := 0
	for _, c := range cands {
		if c.edit != nil {
			nEdit++
		}
	}
	if nEdit == 0 || len(cands) < 2 {
		return nil
	}
	for _, c := range cands {
		if c.edit == nil {
			continue
		}
		path := relPath(c.edit.Path)
		before, err := a.W.ReadFile(path)
		if err != nil {
			c.probe = "the file does not exist"
			continue
		}
		e := *c.edit
		out, code := a.applyEdit(ctx, &e)
		if code != 0 {
			c.probe = "the edit cannot be applied: " + firstLine(strings.TrimPrefix(out, "error: "), 160)
			continue
		}
		cmd := probeCommand(ts, path, a.Files)
		r, err := a.W.Exec(ctx, cmd, sandbox.ExecOptions{Timeout: 60 * time.Second})
		if werr := a.W.WriteFile(ctx, path, before); werr != nil {
			return werr
		}
		if err != nil {
			return err
		}
		res := strings.TrimSpace(r.Stdout + r.Stderr)
		lines := strings.Split(res, "\n")
		if len(lines) > 4 {
			lines = lines[len(lines)-4:]
		}
		c.probe = fmt.Sprintf("`%s` exited %d: %s", cmd, r.ExitCode, clip(strings.Join(lines, " | "), 4, 300))
		a.Trace.Add(trace.Record{Kind: trace.KindStep, Turn: a.turn, Step: ts.step, Action: "probe", Text: c.text, Output: c.probe})
	}
	return nil
}

// probeCommand picks the check for an edit: the latest test run in this
// turn, else the project's Python tests, plus a syntax check of the file.
func probeCommand(ts *turnState, path string, files []string) string {
	var test string
	for i := len(ts.steps) - 1; i >= 0 && test == ""; i-- {
		t := ts.steps[i].Text
		isTest := false
		for _, m := range []string{"unittest", "pytest", "go test", "npm test", "make test", "cargo test"} {
			isTest = isTest || strings.Contains(t, m)
		}
		if ts.steps[i].Action == "run_command" && isTest && !strings.Contains(t, "<<") && !strings.Contains(t, "sed -i") {
			test = t
		}
	}
	if test == "" {
		for _, f := range files {
			if strings.HasPrefix(f, "tests/") && strings.HasSuffix(f, ".py") {
				test = "python3 -m unittest discover -s tests -q 2>&1"
				break
			}
		}
	}
	var parts []string
	if strings.HasSuffix(path, ".py") {
		parts = append(parts, "python3 -m py_compile "+path)
	}
	if test != "" {
		parts = append(parts, test)
	}
	if len(parts) == 0 {
		return "cat " + path + " | head -40"
	}
	return strings.Join(parts, " && ")
}

// relPath turns the paths models write (/work/x, ./x, /x) into project paths.
func relPath(p string) string {
	p = strings.TrimSpace(p)
	p = strings.TrimPrefix(p, "/work/")
	p = strings.TrimPrefix(p, "./")
	return strings.TrimLeft(p, "/")
}
