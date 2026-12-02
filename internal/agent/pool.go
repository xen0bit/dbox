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
	Snippets bool    // add the decision-only composition as a command candidate
	Extract  bool    // add output lines as reply candidates (Reply=decide)
}

type poolCand struct {
	text   string
	source string // prompt name, "snippet", "output"
	n      int    // how many samples proposed it (votes)
	snip   string
	greedy bool // proposed by sample 0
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
	add := func(list *[]*poolCand, text, source, snip string, greedy bool) {
		text = strings.TrimSpace(text)
		if text == "" {
			return
		}
		if c, ok := byText[text]; ok {
			c.n++
			c.greedy = c.greedy || greedy
			return
		}
		c := &poolCand{text: text, source: source, n: 1, snip: snip, greedy: greedy}
		byText[text] = c
		*list = append(*list, c)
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
	options := map[string]any{}
	keyOf := map[string]*poolCand{}
	for _, c := range cands {
		k := uniqueKey(trimKey(c.text), keyOf)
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
		if _, dup := keyOf[k]; dup || len(options) >= 200 {
			continue
		}
		keyOf[k] = c
		options[k] = nil
	}
	out, err := a.ask(ctx, ts, p.Answer, "pool:answer", a.views(ts).With("options", options))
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
