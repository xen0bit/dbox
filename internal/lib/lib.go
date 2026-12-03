// Package lib is the self-growing decision library: procedures (small
// decision graphs written by an LLM for one task family in one project) and
// the runner that walks them with the decision model alone.
//
// A procedure is a list of nodes. Decision nodes (choice, noul, span) ask the
// decision model one specific question over only the inputs they name; tool
// nodes (read, run, write) use the same three tools as the LLM's loop; a
// reply node answers. When a decision is not confident enough the walk stops
// at that node and the caller hands it to the LLM (see docs/DESIGN-library.md).
package lib

import (
	"context"
	"fmt"
	"github.com/xen0bit/dbox/internal/tools"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/xen0bit/dbox/internal/decide"
	"gopkg.in/yaml.v3"
)

// Procedure is one learned decision graph.
type Procedure struct {
	Name     string   `yaml:"procedure"`
	Version  string   `yaml:"version"`
	Parent   string   `yaml:"parent,omitempty"`
	Note     string   `yaml:"note,omitempty"`
	Author   string   `yaml:"author,omitempty"`
	Examples []string `yaml:"examples"`        // requests it served; recall matches against these
	Entry    []Node   `yaml:"entry,omitempty"` // noul gates that reject a wrong recall
	// requests of another kind that its gates once let in; tightened gates must reject them
	NotExamples []string `yaml:"not_examples,omitempty"`
	Nodes       []Node   `yaml:"nodes"`
	Stats       Stats    `yaml:"stats"`
	Path        string   `yaml:"-"`
}

// Stats are use counts.
type Stats struct {
	Uses     int `yaml:"uses"`
	OK       int `yaml:"ok"`
	Handoffs int `yaml:"handoffs"`
	Checked  int `yaml:"checked"` // results checked right in a row, this version
	Wrong    int `yaml:"wrong"`   // results a check found wrong
}

// Node is one step. Exactly one of Choice, Noul, Span, Read, Run, Write,
// Reply, LLM is set.
type Node struct {
	ID      string     `yaml:"id,omitempty"`
	Choice  string     `yaml:"choice,omitempty"`  // question; options from Options
	Options *Options   `yaml:"options,omitempty"` // for choice
	Noul    string     `yaml:"noul,omitempty"`    // yes/no question; "no" stops the walk
	Span    string     `yaml:"span,omitempty"`    // short text read from the inputs in See
	See     []string   `yaml:"see,omitempty"`     // node ids the question sees (the request always)
	Read    string     `yaml:"read,omitempty"`    // path template
	Run     string     `yaml:"run,omitempty"`     // command template
	Write   *WriteSpec `yaml:"write,omitempty"`
	Each    string     `yaml:"each,omitempty"` // repeat this node for every line of that node's value; {it} is the line
	Reply   string     `yaml:"reply,omitempty"`
	LLM     string     `yaml:"llm,omitempty"`      // a deliberate LLM leaf: always handed off with this instruction
	MinProb float64    `yaml:"min_prob,omitempty"` // below this the walk stops here (default 0.5)
	// noul criteria: concrete situations that mean yes and no
	Yes string `yaml:"yes,omitempty"`
	No  string `yaml:"no,omitempty"`
	// choice: a companion yes/no asked with it ("does any option fit?"),
	// seeing the options as `options`. With it, the choice is taken when
	// present is clearly yes and refused when clearly no, rather than gated
	// on the top option's probability.
	Present string `yaml:"present,omitempty"`
}

// Options are where a choice's options come from: lines of a command's
// output, lines of an earlier node's value, or a fixed list.
type Options struct {
	Run     string   `yaml:"run,omitempty"`
	LinesOf string   `yaml:"lines_of,omitempty"`
	List    []string `yaml:"list,omitempty"`
}

// WriteSpec is an edit: replace Old with New in Path (all templates).
type WriteSpec struct {
	Path string `yaml:"path"`
	Old  string `yaml:"old"`
	New  string `yaml:"new"`
}

// Kind names what a node does.
func (n *Node) Kind() string {
	switch {
	case n.Choice != "":
		return "choice"
	case n.Noul != "":
		return "noul"
	case n.Span != "":
		return "span"
	case n.Read != "":
		return "read"
	case n.Run != "":
		return "run"
	case n.Write != nil:
		return "write"
	case n.Reply != "":
		return "reply"
	case n.LLM != "":
		return "llm"
	}
	return ""
}

// Tools are the three tools the walk may use (*tools.Tools in dbox).
type Tools interface {
	Read(ctx context.Context, path string, from, to int) tools.Result
	Run(ctx context.Context, cmd string) (tools.Result, error)
	Write(ctx context.Context, path, old, new string) tools.Result
}

// Event is one node's outcome, for traces.
type Event struct {
	Node   string
	Kind   string
	Value  string
	Prob   float64
	Inputs int    // characters the decision model saw
	Detail string // choice: the top options with probabilities
}

// Result is the outcome of a walk.
type Result struct {
	Done    bool // reached a reply
	Reply   string
	StuckAt string            // node id where the walk stopped (not Done)
	AtEntry bool              // it stopped at an entry gate: the request is another kind
	Why     string            // why it stopped
	Values  map[string]string // node values so far (the handoff's context)
	Events  []Event
	Changed bool // a write happened
}

// Walk runs a procedure for one request with the decision model and tools.
func Walk(ctx context.Context, p *Procedure, request string, m decide.Model, t Tools) (Result, error) {
	r := Result{Values: map[string]string{"request": request}}
	for i := range p.Entry {
		n := p.Entry[i]
		if n.ID == "" {
			n.ID = fmt.Sprintf("entry%d", i+1)
		}
		if n.MinProb == 0 {
			n.MinProb = 0.7 // an unsettled gate (0.3-0.7) goes to the LLM
		}
		ok, err := step(ctx, &n, &r, m, t)
		if err != nil || !ok {
			r.AtEntry = err == nil
			return r, err
		}
	}
	for i := range p.Nodes {
		n := p.Nodes[i]
		if n.ID == "" {
			n.ID = fmt.Sprintf("n%d", i+1)
		}
		ok, err := step(ctx, &n, &r, m, t)
		if err != nil || !ok || r.Done {
			return r, err
		}
	}
	if !r.Done {
		r.StuckAt, r.Why = "end", "the procedure ended without a reply"
	}
	return r, nil
}

func (n *Node) min() float64 {
	if n.MinProb > 0 {
		return n.MinProb
	}
	return 0.5
}

// step runs one node; false stops the walk (r.StuckAt says where).
func step(ctx context.Context, n *Node, r *Result, m decide.Model, t Tools) (bool, error) {
	stop := func(why string, p float64) (bool, error) {
		r.StuckAt, r.Why = n.ID, why
		r.Events = append(r.Events, Event{Node: n.ID, Kind: n.Kind(), Prob: p, Value: "(stopped) " + why})
		return false, nil
	}
	if n.Each != "" {
		lines := nonEmptyLines(r.Values[n.Each])
		if len(lines) == 0 {
			return stop("nothing to repeat over in "+n.Each, 0)
		}
		var outs []string
		for _, l := range lines {
			r.Values["it"] = l
			one := *n
			one.Each = ""
			if ok, err := step(ctx, &one, r, m, t); err != nil || !ok {
				return ok, err
			}
			outs = append(outs, r.Values[n.ID])
		}
		r.Values[n.ID] = strings.Join(outs, "\n")
		delete(r.Values, "it")
		return true, nil
	}
	fill := func(s string) string { return Fill(s, r.Values) }
	switch n.Kind() {
	case "read", "run", "write":
		ts := []string{n.Read, n.Run}
		if n.Write != nil {
			ts = append(ts, n.Write.Path, n.Write.Old, n.Write.New)
		}
		for _, t := range ts {
			if _, bad := fillChecked(t, r.Values); len(bad) > 0 {
				return stop(holeWhy(bad, r.Values), 0)
			}
		}
	}
	state := func() (map[string]any, int) {
		st := map[string]any{"request": r.Values["request"]}
		size := len(r.Values["request"])
		for _, id := range n.See {
			st[id] = r.Values[id]
			size += len(r.Values[id])
		}
		return st, size
	}
	switch n.Kind() {
	case "choice":
		opts, empty, err := options(ctx, n.Options, r.Values, t)
		if err != nil {
			return false, err
		}
		if len(opts) == 0 {
			return stop("no options: "+empty, 0)
		}
		if len(opts) == 1 {
			r.Values[n.ID] = opts[0]
			r.Events = append(r.Events, Event{Node: n.ID, Kind: "choice", Value: opts[0], Prob: 1})
			return true, nil
		}
		crit := map[string]any{}
		for _, o := range opts {
			crit[o] = nil
		}
		st, size := state()
		qs := map[string]any{"q": map[string]any{"type": "choice", "instructions": fill(n.Choice), "criteria": crit}}
		if n.Present != "" {
			st["options"] = strings.Join(opts, "\n")
			pq := map[string]any{"type": "noul", "instructions": fill(n.Present)}
			if n.Yes != "" && n.No != "" {
				pq["criteria"] = map[string]any{"true": fill(n.Yes), "false": fill(n.No)}
			}
			qs["present"] = pq
		}
		a, err := m.Ask(ctx, st, qs)
		if err != nil {
			return false, err
		}
		best, p := topChoice(a.Raw["q"])
		ev := Event{Node: n.ID, Kind: "choice", Value: best, Prob: p, Inputs: size, Detail: topN(a.Raw["q"], 3)}
		if n.Present != "" {
			pq, _ := a.Raw["present"].(map[string]any)
			pp, _ := pq["noul"].(float64)
			ev.Detail += fmt.Sprintf("; present %.2f", pp)
			r.Events = append(r.Events, ev)
			switch {
			case pp < 0.3:
				return stop(fmt.Sprintf("no option fits (present %.2f)", pp), pp)
			case pp < 0.7 && p < n.min():
				return stop(fmt.Sprintf("not sure an option fits (present %.2f, best %.2f)", pp, p), p)
			}
		} else {
			r.Events = append(r.Events, ev)
			if p < n.min() {
				return stop(fmt.Sprintf("not sure which option (best %.2f)", p), p)
			}
		}
		r.Values[n.ID] = best
	case "noul":
		st, size := state()
		q := map[string]any{"type": "noul", "instructions": fill(n.Noul)}
		if n.Yes != "" && n.No != "" {
			q["criteria"] = map[string]any{"true": fill(n.Yes), "false": fill(n.No)}
		}
		a, err := m.Ask(ctx, st, map[string]any{"q": q})
		if err != nil {
			return false, err
		}
		q, _ = a.Raw["q"].(map[string]any)
		p, _ := q["noul"].(float64)
		r.Events = append(r.Events, Event{Node: n.ID, Kind: "noul", Value: fmt.Sprintf("%.2f", p), Prob: p, Inputs: size})
		if p < n.min() {
			return stop(fmt.Sprintf("answered no (P(yes)=%.2f)", p), p)
		}
		r.Values[n.ID] = "yes"
	case "span":
		st, size := state()
		a, err := m.Ask(ctx, st, map[string]any{"q": map[string]any{"type": "text", "instructions": fill(n.Span)}})
		if err != nil {
			return false, err
		}
		q, _ := a.Raw["q"].(map[string]any)
		v, _ := q["text"].(string)
		p, _ := q["span_prob"].(float64)
		r.Events = append(r.Events, Event{Node: n.ID, Kind: "span", Value: v, Prob: p, Inputs: size})
		if v == "" || p < n.min() {
			return stop(fmt.Sprintf("could not read it (P=%.2f)", p), p)
		}
		r.Values[n.ID] = v
	case "read":
		path := fill(n.Read)
		res := t.Read(ctx, path, 0, 0)
		if !res.OK() {
			r.StuckAt, r.Why = n.ID, "read failed: "+firstLine(res.Out)
			r.Events = append(r.Events, Event{Node: n.ID, Kind: "read", Value: path})
			return false, nil
		}
		r.Values[n.ID] = res.Value
		r.Events = append(r.Events, Event{Node: n.ID, Kind: "read", Value: path, Prob: 1})
	case "run":
		cmd := fill(n.Run)
		res, err := t.Run(ctx, cmd)
		if err != nil {
			return false, err
		}
		r.Values[n.ID] = res.Value
		if !res.OK() {
			// the whole outcome (stdout, stderr, exit code), tail kept
			r.StuckAt, r.Why = n.ID, fmt.Sprintf("command failed: %s", lastLines(res.Out, 4))
			r.Events = append(r.Events, Event{Node: n.ID, Kind: "run", Value: cmd})
			return false, nil
		}
		r.Events = append(r.Events, Event{Node: n.ID, Kind: "run", Value: cmd, Prob: 1})
	case "write":
		path, old, nw := fill(n.Write.Path), fill(n.Write.Old), fill(n.Write.New)
		res := t.Write(ctx, path, old, nw)
		r.Events = append(r.Events, Event{Node: n.ID, Kind: "write", Value: path, Prob: 1})
		if !res.OK() {
			return stop("write failed: "+firstLine(res.Out), 0)
		}
		r.Values[n.ID] = res.Out
		r.Changed = true
	case "reply":
		out, bad := fillChecked(n.Reply, r.Values)
		if len(bad) > 0 {
			return stop(holeWhy(bad, r.Values), 0)
		}
		r.Reply, r.Done = out, true
		r.Events = append(r.Events, Event{Node: n.ID, Kind: "reply", Value: r.Reply, Prob: 1})
	case "llm":
		return stop("LLM step: "+fill(n.LLM), 0)
	default:
		return false, fmt.Errorf("node %s: no kind", n.ID)
	}
	return true, nil
}

// options lists a choice's options; with none, empty says why (the command
// and what it printed, or the empty node).
func options(ctx context.Context, o *Options, vals map[string]string, t Tools) (opts []string, empty string, err error) {
	if o == nil {
		return nil, "the choice has no options", nil
	}
	var lines []string
	switch {
	case o.Run != "":
		cmd := Fill(o.Run, vals)
		res, err := t.Run(ctx, cmd)
		if err != nil {
			return nil, "", err
		}
		lines = nonEmptyLines(res.Value)
		empty = fmt.Sprintf("the options command %q printed no lines; it showed: %s", cmd, lastLines(res.Out, 4))
	case o.LinesOf != "":
		lines = nonEmptyLines(vals[o.LinesOf])
		empty = fmt.Sprintf("%s, whose lines are the options, is empty", o.LinesOf)
	default:
		for _, l := range o.List {
			lines = append(lines, Fill(l, vals))
		}
	}
	// unique, capped: a choice over hundreds of lines is not a narrow question
	seen := map[string]bool{}
	var out []string
	for _, l := range lines {
		if !seen[l] && len(out) < 120 {
			seen[l] = true
			out = append(out, l)
		}
	}
	return out, empty, nil
}

func topChoice(raw any) (string, float64) {
	q, _ := raw.(map[string]any)
	ps, _ := q["probabilities"].(map[string]any)
	best, bp := "", -1.0
	for k, v := range ps {
		p, _ := v.(float64)
		if p > bp || (p == bp && k < best) {
			best, bp = k, p
		}
	}
	return best, bp
}

func nonEmptyLines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, strings.TrimRight(l, "\r"))
		}
	}
	return out
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

var holeRe = regexp.MustCompile(`\{([a-z][a-z0-9_]*)(\|[a-z]+[0-9]*)*\}`)

// Fill substitutes {id} and {id|filter|...} with node values. Filters:
// line (drop a leading "N<tab>" or "path:N:" from read/grep output), key and
// value (the parts of a "key = value" or "key: value" line), path and lineno
// (of a "path:N:text" grep line), trim.
func Fill(s string, vals map[string]string) string {
	out, _ := fillChecked(s, vals)
	return out
}

// fillChecked fills the holes and reports the ones whose filter does not
// apply to the value (such as {x|path} on a line read from one file); those
// holes are left as written.
func fillChecked(s string, vals map[string]string) (string, []string) {
	var bad []string
	out := holeRe.ReplaceAllStringFunc(s, func(h string) string {
		parts := strings.Split(h[1:len(h)-1], "|")
		v, ok := vals[parts[0]]
		if !ok {
			return h
		}
		for _, f := range parts[1:] {
			var fine bool
			if v, fine = filter(f, v); !fine {
				bad = append(bad, h)
				return h
			}
		}
		return v
	})
	return out, bad
}

var (
	numberedRe = regexp.MustCompile(`^\s*(\d+)\t(.*)$`)                      // read output
	grepRe     = regexp.MustCompile(`^([^:\s]*[^:\s\d][^:\s]*):(\d+):(.*)$`) // grep -n / rg -n output (a path has a non-digit: 12:30:00 is a time)
	grep1Re    = regexp.MustCompile(`^(\d+):(.*)$`)                          // grep -n on one file: no path
	clockRe    = regexp.MustCompile(`^\d{1,2}:\d{2}\b`)                      // 12:30... is a time, not line 12
	stampRe    = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}[T ]\d{1,2}:\d{2}`)   // 2026-11-17T20:04... is a time, not path:line
)

// filter applies one filter; false when it does not apply to v.
// bareNumbered matches "N:text" (grep -n on one file), not a clock time.
func bareNumbered(v string) []string {
	if clockRe.MatchString(v) {
		return nil
	}
	return grep1Re.FindStringSubmatch(v)
}

// grepLine matches "path:N:text" (grep -n / rg -n over files), not a line
// that starts with a date-time.
func grepLine(v string) []string {
	if stampRe.MatchString(v) {
		return nil
	}
	return grepRe.FindStringSubmatch(v)
}

func filter(f, v string) (string, bool) {
	switch f {
	case "line":
		if m := numberedRe.FindStringSubmatch(v); m != nil {
			return m[2], true
		}
		if m := grepLine(v); m != nil {
			return m[3], true
		}
		if m := bareNumbered(v); m != nil {
			return m[2], true
		}
		return v, true
	case "lineno":
		if m := numberedRe.FindStringSubmatch(v); m != nil {
			return m[1], true
		}
		if m := grepLine(v); m != nil {
			return m[2], true
		}
		if m := bareNumbered(v); m != nil {
			return m[1], true
		}
		return "", false
	case "path":
		if m := grepLine(v); m != nil {
			return m[1], true
		}
		// a bare path (a line of ls/find output) is its own path
		if t := strings.TrimSpace(v); t != "" && !strings.ContainsAny(t, " \t=") && !numberedRe.MatchString(v) {
			return t, true
		}
		return "", false
	case "key", "value":
		l, _ := filter("line", v)
		i := strings.IndexAny(l, "=:")
		if i < 0 {
			return "", false
		}
		if f == "key" {
			return strings.TrimSpace(l[:i]), true
		}
		return strings.TrimSpace(l[i+1:]), true
	case "trim":
		return strings.TrimSpace(v), true
	}
	if strings.HasPrefix(f, "field") {
		var k int
		if _, err := fmt.Sscanf(f, "field%d", &k); err == nil && k > 0 {
			l, _ := filter("line", v)
			if fs := strings.Fields(l); k <= len(fs) {
				return fs[k-1], true
			}
		}
		return "", false
	}
	return v, false
}

// Recall ranks the procedures by how well their example requests match the
// request and returns the best one. A procedure with entry gates is returned
// whenever it ranks first (its own specific yes/no questions decide, in
// Walk); one without them must also beat "none" by min.
//
// It also returns the probability of "none", so callers can tell a near miss
// (a related procedure that its own gate rejects) from an unrelated request.
func Recall(ctx context.Context, procs []*Procedure, request string, m decide.Model, min float64) (*Procedure, float64, float64, error) {
	const none = "(none of these: a different kind of request)"
	byKey := map[string]*Procedure{}
	crit := map[string]any{none: nil}
	for _, p := range procs {
		for _, ex := range p.Examples {
			k := ex
			if len(k) > 200 {
				k = k[:200]
			}
			if _, dup := byKey[k]; !dup {
				byKey[k] = p
				crit[k] = nil
			}
		}
	}
	if len(byKey) == 0 {
		return nil, 0, 0, nil
	}
	a, err := m.Ask(ctx, map[string]any{"request": request}, map[string]any{"q": map[string]any{"type": "choice",
		"instructions": "Which earlier request is the same kind of request as `request`, so that the same steps would serve it with other names or values? An identical request counts.",
		"criteria":     crit}})
	if err != nil {
		return nil, 0, 0, err
	}
	q, _ := a.Raw["q"].(map[string]any)
	ps, _ := q["probabilities"].(map[string]any)
	// sum example probabilities per procedure
	score := map[*Procedure]float64{}
	for k, v := range ps {
		if p := byKey[k]; p != nil {
			f, _ := v.(float64)
			score[p] += f
		}
	}
	var best *Procedure
	bp := -1.0
	for p, s := range score {
		if s > bp || (s == bp && p.Name < best.Name) {
			best, bp = p, s
		}
	}
	if best == nil {
		return nil, 0, 0, nil
	}
	pn, _ := ps[none].(float64)
	if len(best.Entry) > 0 {
		return best, bp, pn, nil
	}
	if bp < min || bp < pn {
		return nil, bp, pn, nil
	}
	return best, bp, pn, nil
}

// Load reads every procedure under dir (dir/<name>/<version>.yaml), keeping
// the newest version of each.
func Load(dir string) ([]*Procedure, error) {
	files, _ := filepath.Glob(filepath.Join(dir, "*", "v*.yaml"))
	sort.Strings(files)
	latest := map[string]*Procedure{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		var p Procedure
		if err := yaml.Unmarshal(b, &p); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		p.Path = f
		if q, ok := latest[p.Name]; !ok || q.Version < p.Version {
			latest[p.Name] = &p
		}
	}
	var out []*Procedure
	for _, p := range latest {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Save writes a procedure as dir/<name>/<version>.yaml.
func Save(dir string, p *Procedure) error {
	d := filepath.Join(dir, p.Name)
	if err := os.MkdirAll(d, 0o755); err != nil {
		return err
	}
	b, err := yaml.Marshal(p)
	if err != nil {
		return err
	}
	p.Path = filepath.Join(d, p.Version+".yaml")
	return os.WriteFile(p.Path, b, 0o644)
}

func topN(raw any, n int) string {
	q, _ := raw.(map[string]any)
	ps, _ := q["probabilities"].(map[string]any)
	type kv struct {
		k string
		p float64
	}
	var all []kv
	for k, v := range ps {
		p, _ := v.(float64)
		all = append(all, kv{k, p})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].p > all[j].p })
	var parts []string
	for i := 0; i < len(all) && i < n; i++ {
		k := all[i].k
		if len(k) > 80 {
			k = k[:80] + "…"
		}
		parts = append(parts, fmt.Sprintf("%q %.2f", k, all[i].p))
	}
	return strings.Join(parts, ", ")
}

func firstLines(s string, n int) string {
	ls := strings.SplitN(strings.TrimSpace(s), "\n", n+1)
	if len(ls) > n {
		ls = ls[:n]
	}
	out := strings.Join(ls, " | ")
	if len(out) > 300 {
		out = out[:300]
	}
	return out
}

func holeWhy(bad []string, vals map[string]string) string {
	h := bad[0]
	id := strings.Split(h[1:len(h)-1], "|")[0]
	return fmt.Sprintf("%s does not apply to the value of %s (%q)", h, id, firstLines(vals[id], 1))
}

// GatesPass reports whether p's entry gates all say yes to request.
func GatesPass(ctx context.Context, p *Procedure, request string, m decide.Model) (bool, error) {
	q := &Procedure{Name: p.Name, Entry: p.Entry, Nodes: []Node{{Reply: "ok"}}}
	r, err := Walk(ctx, q, request, m, nil)
	return r.Done, err
}

func lastLines(s string, n int) string {
	ls := strings.Split(strings.TrimSpace(s), "\n")
	if len(ls) > n {
		ls = ls[len(ls)-n:]
	}
	out := strings.Join(ls, " | ")
	if len(out) > 300 {
		out = out[len(out)-300:]
	}
	return out
}

// Holes lists the node ids a template's {holes} refer to.
func Holes(s string) []string {
	var out []string
	for _, m := range holeRe.FindAllStringSubmatch(s, -1) {
		out = append(out, m[1])
	}
	return out
}
