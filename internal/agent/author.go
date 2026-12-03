package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/xen0bit/dbox/internal/lib"
	"github.com/xen0bit/dbox/internal/llm"
	"github.com/xen0bit/dbox/internal/sandbox"
	"github.com/xen0bit/dbox/internal/tools"
	"github.com/xen0bit/dbox/internal/trace"
)

// KindAuthor trace records say what happened to an authored procedure.
const KindAuthor = "author"

const authorSystem = `You write procedures for a small, fast decision model that will handle future requests of the same kind in this project without you.

The decision model cannot write text. It can only:
- choice: pick one option from a list the procedure gets from the project (the output lines of a command, or the lines of an earlier node's value)
- noul: answer a yes/no question
- span: copy a short piece of text out of the request or an earlier node's value
Writing its questions (each is answered on its own, seeing only the request and the node values listed in see):
- One judgment per question, one a person could make at a glance. Beware "or" and "and": two conditions are two questions.
- Ask the concrete, observable thing, and name the subject directly: "Which line sets the setting the user asks about?", not "Which line is relevant?".
- Anchor intent to the user's goal ("the file the user wants changed").
- Write plainly: no preambles, no lists of things to consider, no output format. Phrase it so that the true answer is yes.
- Select instead of generate: prefer choice to span. A span works only for text the request states word for word (a new value, a name spelled as in the code). When a value must match something in the project (a setting key, a file, a section, a function) and requests may word it differently ("max connections" for MAX_CONN, "production" for prod.yaml), list the candidates with a run node and choose among its lines; take parts of the chosen line with filters.
- A choice always picks something, even when nothing fits. Give it present: a yes/no about whether any of the options fits ("Does one of the options set the setting the user asks about?").
- Give a noul yes and no criteria, each a concrete situation ("the request asks to read a value without changing it" / "the request asks to change a value"), not "not X".
- Entry gates decide whether the procedure fits: one gate per condition, about the kind of request, never about one request's names or values. A gate sees only the request's words, never the project: ask what the request says ("Does the request ask what something is set to, without asking to change it?"), never whether something exists in the project ("...a setting in the project?" cannot be answered from the request).

A procedure is JSON: name (lowercase words joined by hyphens), examples (3-6 requests of this kind: the original plus variants with other names and values), near_misses (2-4 requests that look like this kind but need another answer or other steps: for "Which tests fail on main?", "Which tests are slowest?" and "Fix the failing tests"), entry (yes/no gates; all must be yes or the procedure is not used, and some gate must say no to every near miss: name in its no criterion what sets the near misses apart), and nodes, run in order. Each node has a kind and an id; its value can be used later as {id}:
- choice: text is the question; options: {"command": a command whose output lines are the options} or {"lines_of": the id of an earlier node}; present: the yes/no that some option fits, with yes and no as its criteria.
- noul: text is the question; yes and no.
- span: text says exactly what to copy; see lists earlier node ids to copy from (the request is always seen).
- read: text is the path; the value is the file with line numbers ("12<TAB>text").
- run: text is a read-only shell command; the value is its output.
- write: path, old (exact text) and new.
- reply: text is the answer template.
- llm: text is an instruction, for a step that needs real writing (new code, prose); it is handed to an LLM.
Optional on any node: each (an earlier id): repeat the node for every line of that value, with the line as {it}.
Filters for a line value: {x|line} (text without its line number), {x|lineno}, {x|path} (of a path:N:text grep line or a bare path), {x|key} and {x|value} (of a "key = value" or "key: value" line), {x|field1}, {x|field2}, ... (the Nth whitespace-separated field, such as a log line's timestamp). A filter that does not fit the value stops the procedure.

Rules:
- Anything that changes between requests of this kind (names, environments, numbers, new values) must come from a choice or span node; never write it literally into a command, path, write or reply.
- Options come from the project, never from a list you write.
- Use only what the steps below showed to work. Keep it short: usually 3-7 nodes.`

// learn teaches the library from a turn the LLM did.
func (a *Agent) learn(ctx context.Context, t *turn, reply string, l learning) error {
	if l.stuck == nil && !l.miss {
		return nil
	}
	b := a.budget()
	key := t.task
	if ok, why := b.allow(ctx, a, key); !ok {
		a.Trace.Add(trace.Record{Kind: KindAuthor, Turn: a.turn, Outcome: "skipped (budget)", Text: why})
		a.send(Event{Kind: "learning", Detail: why})
		// recording costs no LLM call: the request is remembered anyway
		if rerr := a.record(ctx, t, reply); rerr != nil {
			a.emit("note", "could not record the turn: "+rerr.Error(), 0)
		}
		if err := b.save(); err != nil {
			a.emit("note", "budget: "+err.Error(), 0)
		}
		return nil
	}
	var err error
	switch {
	case l.stuck != nil:
		err = a.learnFromHandoff(ctx, t, reply, l.stuck, l.why)
	default:
		err = a.author(ctx, t, reply, l.near, "")
	}
	// the budget tracks whether the LLM can write procedures for this kind
	b.record(key, err == nil)
	if err != nil {
		// it could not: remember what worked, without it
		if rerr := a.record(ctx, t, reply); rerr == nil {
			a.emit("note", "the LLM could not write a general procedure ("+firstLine(err.Error())+"); recorded this request instead", 0)
			err = nil
		} else {
			a.emit("note", "could not record the turn either: "+rerr.Error(), 0)
		}
	}
	if err := b.save(); err != nil {
		a.emit("note", "budget: "+err.Error(), 0)
	}
	return err
}

// author has the LLM compile the turn into a procedure, checks it, and
// saves it. With base, the author sees that procedure (recall's near miss,
// or the one that stopped partway, explained by why) and may extend it into
// its next version or write a separate one.
func (a *Agent) author(ctx context.Context, t *turn, reply string, base *lib.Procedure, why string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "Request: %s\n\nWhat was done (tool calls and their output):\n", t.task)
	var evidence strings.Builder
	n := 0
	for _, s := range t.steps {
		if s.Src != "llm" {
			continue
		}
		n++
		fmt.Fprintf(&b, "\n[%d] %s %s\n%s\n", n, s.Tool, s.Args, tools.Clip(s.Out, 30, 2000))
		evidence.WriteString(s.Out + "\n")
	}
	fmt.Fprintf(&b, "\nFinal reply: %s\n", tools.Clip(reply, 10, 800))
	changed := a.turnChanged(t)
	if len(changed) > 0 {
		b.WriteString("\nChange made:\n")
		for _, c := range a.W.Changes() {
			if _, ok := changed[c.Path]; ok {
				b.WriteString(tools.Clip(sandbox.UnifiedDiff(c.Path, string(c.Old), string(c.New), c.Old == nil, c.Deleted), 40, 2000))
			}
		}
	}
	b.WriteString("\nExample procedures from another project, for the format:\n")
	for _, p := range seedProcedures(a.Seeds) {
		b.WriteString("\n" + specJSON(p) + "\n")
	}
	if base != nil {
		rel := "This project already has a procedure for a related kind of request, but its entry gate said no to this one:"
		if why != "" {
			rel = "This project has a procedure for this kind of request, but when the decision model walked it on this request " + why + ". Here it is:"
		}
		fmt.Fprintf(&b, "\n%s\n%s\n", rel, specJSON(base))
		b.WriteString("Rewrite it so that it serves both its examples and this request: keep what is shared, turn what differs (which setting, which file, which value) into choice or span nodes, widen the entry gates and the name to the common kind, and add this request to the examples. Keep the name unless it is too narrow. If this request is a different kind that only looks similar (it changes something where the procedure only reads, or reads another kind of file), do not merge them: write a separate procedure with a different name.")
	} else {
		b.WriteString("\nNow write the procedure for requests of the same kind as: " + t.task)
	}
	msgs := []llm.Msg{{Role: "system", Content: authorSystem}, {Role: "user", Content: b.String()}}
	var last string
	for attempt := 1; attempt <= a.Attempts; attempt++ {
		start := time.Now()
		a.send(Event{Kind: "learning", Step: attempt, Detail: fmt.Sprintf("writing a procedure (attempt %d of %d)", attempt, a.Attempts)})
		// a retry samples: at temperature 0 the model tends to answer the
		// feedback with the same procedure
		temp := 0.0
		if attempt > 1 {
			temp = 0.7
		}
		r, err := a.Author.ChatJSON(ctx, msgs, procSchema, temp, attempt, 2500)
		if err != nil {
			return err
		}
		a.Trace.Add(trace.Record{Kind: trace.KindLLM, Turn: a.turn, MS: ms(start), Template: "author", Text: r.Text, GenTokens: r.GenTokens})
		last = r.Text
		p, problems := parseSpec(r.Text, t.task, evidence.String())
		kind := "lint"
		if len(problems) == 0 {
			kind = "replay"
			fb, err := a.check(ctx, t, p, reply, base)
			if err != nil {
				return err
			}
			if fb != "" {
				problems = []string{fb}
			}
		}
		if len(problems) == 0 {
			if err := a.admit(p, t.task, base, attempt); err != nil {
				return err
			}
			return nil
		}
		a.Trace.Add(trace.Record{Kind: KindAuthor, Turn: a.turn, Outcome: kind, Text: strings.Join(problems, "\n")})
		a.send(Event{Kind: "learning", Step: attempt, Detail: "rejected (" + kind + "): " + firstLine(strings.Join(problems, "; "))})
		msgs = append(msgs, llm.Msg{Role: "assistant", Content: r.Text},
			llm.Msg{Role: "user", Content: "Fix these problems and answer with the whole corrected procedure:\n- " + strings.Join(problems, "\n- ")})
	}
	return fmt.Errorf("author gave up after %d attempts: %s", a.Attempts, firstLine(last))
}

// admit names, versions and saves an accepted procedure.
func (a *Agent) admit(p *lib.Procedure, task string, base *lib.Procedure, attempt int) error {
	p.Author = fmt.Sprintf("llm attempt %d", attempt)
	if !containsFold(p.Examples, task) {
		p.Examples = append([]string{task}, p.Examples...)
	}
	switch {
	case base != nil && base.Author != "seed" && p.Name == base.Name:
		// base's next version: its examples, near misses and counts carry
		// over; its trust does not (a new version is checked afresh)
		p.Parent, p.Version, p.Stats = base.Version, nextVersion(base.Version), base.Stats
		p.Stats.Checked = 0
		for _, n := range base.NotExamples {
			if !containsFold(p.NotExamples, n) && !containsFold(p.Examples, n) {
				p.NotExamples = append(p.NotExamples, n)
			}
		}
		for _, ex := range base.Examples {
			if !containsFold(p.Examples, ex) {
				p.Examples = append(p.Examples, ex)
			}
		}
	default:
		// a new procedure (a seed is an example, never the user's own)
		if base != nil && base.Author == "seed" {
			p.Parent = "seed:" + base.Name + "@" + base.Version
			if p.Name == base.Name {
				p.Name += "-project"
			}
		}
		p.Version = "v01"
		p.Name = a.freeName(p.Name)
	}
	if err := lib.Save(a.Library, p); err != nil {
		return err
	}
	a.Trace.Add(trace.Record{Kind: KindAuthor, Turn: a.turn, Outcome: "saved " + p.Name + "@" + p.Version, Text: p.Path})
	a.emit("learn", "learned "+p.Name+"@"+p.Version, 1)
	return nil
}

func (a *Agent) freeName(name string) string {
	for n := name; ; n += "-2" {
		if _, err := os.Stat(filepath.Join(a.Library, n)); os.IsNotExist(err) {
			return n
		}
	}
}

func nextVersion(v string) string {
	n := 0
	fmt.Sscanf(strings.TrimPrefix(v, "v"), "%d", &n)
	return fmt.Sprintf("v%02d", n+1)
}

// seedProcedures are the example procedures shown to the author.
func seedProcedures(dir string) []*lib.Procedure {
	if dir == "" {
		return nil
	}
	ps, _ := lib.Load(dir)
	return ps
}

// ---- checks before a procedure is kept ----

// check replays p with d1: on the original request (it must reproduce the
// LLM's result), on base's earlier examples when p is base's next version
// (they must still get through), and on p's other examples (an LLM judge
// reads the results). It returns feedback for the author, "" when all pass.
func (a *Agent) check(ctx context.Context, t *turn, p *lib.Procedure, reply string, base *lib.Procedure) (string, error) {
	fb, err := a.replayOriginal(ctx, t, p, reply)
	if err != nil || fb != "" {
		return fb, err
	}
	if fb, err := a.checkNearMisses(ctx, p); err != nil || fb != "" {
		return fb, err
	}
	if base != nil && base.Author != "seed" && p.Name == base.Name {
		for i, ex := range base.Examples {
			if i == 2 {
				break
			}
			tr, err := a.tryOn(ctx, t, p, ex, "lib:replay-old:"+p.Name)
			if err != nil {
				return "", err
			}
			if !tr.Done {
				return fmt.Sprintf("Your rewrite no longer serves an earlier example, %q: it stopped at node %q: %s. Keep it working for the earlier examples too.", ex, tr.StuckAt, tr.Why), nil
			}
		}
	}
	return a.checkVariants(ctx, t, p)
}

// replayOriginal walks p on the request it came from.
func (a *Agent) replayOriginal(ctx context.Context, t *turn, p *lib.Procedure, reply string) (string, error) {
	tr, err := a.tryOn(ctx, t, p, t.task, "lib:replay:"+p.Name)
	if err != nil {
		return "", err
	}
	if !tr.Done {
		return stuckFeedback(p, tr.Result), nil
	}
	if want := a.turnChanged(t); len(want) > 0 || len(tr.changed) > 0 {
		for _, path := range sortedKeys(want) {
			if strings.TrimSpace(tr.changed[path]) != strings.TrimSpace(want[path]) {
				return fmt.Sprintf("I ran your procedure on the original request: it finished, but %s does not end up as your change left it. Its result:\n%s\nFix the write nodes.", path, tools.Clip(tr.changed[path], 20, 1500)), nil
			}
		}
		for path := range tr.changed {
			if _, ok := want[path]; !ok {
				return fmt.Sprintf("I ran your procedure on the original request: it also changed %s, which your change did not touch. Fix the write nodes.", path), nil
			}
		}
		return "", nil
	}
	same, err := a.d1("lib:replay-same:"+p.Name).Ask(ctx, map[string]any{"request": t.task, "reply_a": tr.Reply, "reply_b": reply},
		map[string]any{"q": map[string]any{"type": "noul", "instructions": "Do `reply_a` and `reply_b` give the same answer to `request` (the same value, name or time), whatever their wording?"}})
	if err != nil {
		return "", err
	}
	q, _ := same.Raw["q"].(map[string]any)
	if ps, _ := q["noul"].(float64); ps < 0.5 {
		return fmt.Sprintf("I ran your procedure on the original request: it replied %q, but the right answer was in %q. Fix the nodes that pick or copy the answer.", tools.Clip(tr.Reply, 3, 300), tools.Clip(reply, 3, 300)), nil
	}
	return "", nil
}

// stuckFeedback says where a walk stopped, with advice for that kind of node.
func stuckFeedback(p *lib.Procedure, r lib.Result) string {
	var ev lib.Event
	for _, e := range r.Events {
		if e.Node == r.StuckAt {
			ev = e
		}
	}
	msg := fmt.Sprintf("I ran your procedure on the original request with the decision model. It stopped at node %q (%s): %s.", r.StuckAt, ev.Kind, r.Why)
	switch ev.Kind {
	case "choice":
		if strings.HasPrefix(r.Why, "no options") {
			msg += " Fix where the options come from: a command that lists the candidates in this project, or an earlier node that holds them."
			break
		}
		msg += " Its top options were: " + ev.Detail + ". Name the subject directly and say what distinguishes the right line, give it present (does one of the options fit?), or narrow the options with a better command."
	case "span":
		msg += " The decision model copies text reliably only when it appears word for word. If this value has to match a name in the project (a setting key, a file, a function, a section) that the request may word differently, do not copy it: add a run node that lists the candidates and make this a choice over its lines; then use filters such as {x|key} or {x|value}."
	case "noul":
		q := ""
		for _, n := range append(append([]lib.Node{}, p.Entry...), p.Nodes...) {
			if n.ID == r.StuckAt {
				q = n.Noul
			}
		}
		if strings.HasPrefix(r.StuckAt, "entry") {
			msg += fmt.Sprintf(" The decision model saw only the request %q and the question %q. It cannot see the project, so a gate that depends on what the project contains (whether something is a setting, a file or a function there) is a guess. Rewrite the gate about what the request's words say, or drop it.", r.Values["request"], q)
		} else {
			msg += fmt.Sprintf(" The question was %q. Ask it about something the node values it sees show plainly.", q)
		}
	case "read", "run", "write":
		msg += " It ran: " + ev.Value + ". Check the path or command and the {holes} it uses."
		for _, h := range spanHoles(p, r.StuckAt) {
			msg += fmt.Sprintf(" {%s} was copied from the request as %q; the project may name it differently, so choose it from a listing instead of copying it.", h, r.Values[h])
		}
	case "reply":
		msg += " Fix the reply template's {holes} and filters."
	}
	var got []string
	for _, k := range sortedKeys(r.Values) {
		if v := r.Values[k]; k != "request" && len(v) < 200 {
			got = append(got, fmt.Sprintf("%s=%q", k, v))
		}
	}
	if len(got) > 0 {
		msg += " Values so far: " + strings.Join(got, ", ") + "."
	}
	return msg
}

// spanHoles lists the span nodes whose values fill node id's templates.
func spanHoles(p *lib.Procedure, id string) []string {
	kind := map[string]string{}
	var tmpl []string
	for _, n := range p.Nodes {
		kind[n.ID] = n.Kind()
		if n.ID == id {
			tmpl = []string{n.Read, n.Run}
			if n.Write != nil {
				tmpl = append(tmpl, n.Write.Path, n.Write.Old)
			}
		}
	}
	var out []string
	seen := map[string]bool{}
	for _, t := range tmpl {
		for _, h := range lib.Holes(t) {
			if kind[h] == "span" && !seen[h] {
				seen[h] = true
				out = append(out, h)
			}
		}
	}
	return out
}

const judgeSystem = `You check the work of a small decision model that answered requests by following a procedure. For each numbered request you get what it looked at (command outputs, chosen lines) and its final reply or change. Judge only from that evidence.
A result is ok when the reply or change contains the right answer and states nothing false; wording and extra detail (line numbers, the raw matching line) do not matter. It is wrong for wrong values, wrong settings or files, a missing answer, or a reply that describes a different thing.`

var judgeSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{"verdicts": map[string]any{"type": "array", "items": map[string]any{
		"type":                 "object",
		"properties":           map[string]any{"n": map[string]any{"type": "integer"}, "ok": map[string]any{"type": "boolean"}, "reason": str()},
		"required":             []string{"n", "ok", "reason"},
		"additionalProperties": false,
	}}},
	"required":             []string{"verdicts"},
	"additionalProperties": false,
}

// checkVariants walks p on its other example requests and has the LLM
// judge the results in one call. A walk that stops is fine (that request
// would go to the LLM); a confident wrong answer is not.
func (a *Agent) checkVariants(ctx context.Context, t *turn, p *lib.Procedure) (string, error) {
	var b strings.Builder
	var asked []string
	stopped := 0
	for _, ex := range p.Examples {
		if strings.EqualFold(strings.TrimSpace(ex), strings.TrimSpace(t.task)) || len(asked)+stopped >= 4 {
			continue
		}
		tr, err := a.tryOn(ctx, t, p, ex, "lib:variant:"+p.Name)
		if err != nil {
			return "", err
		}
		if !tr.Done {
			stopped++
			continue
		}
		asked = append(asked, ex)
		fmt.Fprintf(&b, "\n%d. Request: %s\n", len(asked), ex)
		for _, e := range tr.Events {
			if e.Kind == "run" || e.Kind == "read" || e.Kind == "choice" || e.Kind == "span" {
				fmt.Fprintf(&b, "   %s %s: %s -> %s\n", e.Kind, e.Node, firstLine(e.Value), tools.Clip(tr.Values[e.Node], 8, 500))
			}
		}
		for _, path := range sortedKeys(tr.changed) {
			fmt.Fprintf(&b, "   changed %s to:\n%s\n", path, tools.Clip(tr.changed[path], 15, 1000))
		}
		fmt.Fprintf(&b, "   reply: %s\n", tools.Clip(tr.Reply, 4, 400))
	}
	if len(asked) == 0 {
		if stopped > 0 {
			return fmt.Sprintf("I ran your procedure on your other example requests: it stopped on all %d of them, so it only fits the original request. Generalize it: decide what differs between requests instead of fitting this one.", stopped), nil
		}
		return "", nil
	}
	start := time.Now()
	r, err := a.Author.ChatJSON(ctx, []llm.Msg{{Role: "system", Content: judgeSystem}, {Role: "user", Content: b.String()}}, judgeSchema, 0, 1, 800)
	if err != nil {
		return "", err
	}
	a.Trace.Add(trace.Record{Kind: trace.KindLLM, Turn: a.turn, MS: ms(start), Template: "judge", Text: r.Text, GenTokens: r.GenTokens})
	var v struct {
		Verdicts []struct {
			N      int    `json:"n"`
			OK     bool   `json:"ok"`
			Reason string `json:"reason"`
		} `json:"verdicts"`
	}
	if err := json.Unmarshal([]byte(r.Text), &v); err != nil {
		return "", fmt.Errorf("judge: %w", err)
	}
	var wrong []string
	for _, x := range v.Verdicts {
		if !x.OK && x.N >= 1 && x.N <= len(asked) {
			wrong = append(wrong, fmt.Sprintf("for %q: %s", asked[x.N-1], x.Reason))
		}
	}
	if len(wrong) == 0 {
		return "", nil
	}
	return "I ran your procedure on your other example requests and checked the results; some answers are wrong: " + strings.Join(wrong, "; ") + ". Fix the nodes so that they work for every request of this kind, not only the original.", nil
}

// checkNearMisses asks d1 the entry gates on the author's near misses (and
// those earlier versions kept): some gate must say no to each.
func (a *Agent) checkNearMisses(ctx context.Context, p *lib.Procedure) (string, error) {
	var through []string
	m := a.d1("lib:near-miss:" + p.Name)
	for _, n := range p.NotExamples {
		ok, err := lib.GatesPass(ctx, p, n, m)
		if err != nil {
			return "", err
		}
		if ok {
			through = append(through, fmt.Sprintf("%q", n))
		}
	}
	if len(through) == 0 {
		return "", nil
	}
	return fmt.Sprintf("The decision model said yes at every entry gate to the near miss %s, so the procedure would answer it, wrongly. Make some gate say no to it: name in a gate's no criterion what sets it apart, or add a gate about that difference.", strings.Join(through, " and ")), nil
}
