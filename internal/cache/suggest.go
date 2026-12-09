package cache

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/xen0bit/dbox/internal/decide"
)

// Suggesting the next call is a race with the LLM, so code does the
// narrowing and d1 one bundled request:
//
//  1. candidates (SQL): the templates that followed the last call's
//     template, in this project and in the seed (backing off to its
//     family), or, at a turn's start, the first calls of similar earlier
//     requests;
//  2. concrete calls (code): each candidate's holes filled with values
//     from the context: this project's earlier calls of that template, the
//     last calls' arguments, paths in the last output, words of the request;
//  3. ranking (d1): which of these calls should come next, and whether any
//     of them should.

// Step is a call already made this turn.
type Step struct {
	Tool     string
	Args     map[string]any
	Out      string
	Template int64 // its template in the project library (0: unknown)
	Call     Call
}

// State is what a suggestion is made from.
type State struct {
	Request string
	Dir     string // the project directory as paths in outputs may name it
	Steps   []Step // this turn's calls so far
}

// Suggestion is a concrete next call.
type Suggestion struct {
	Template Template
	Tool     string
	Args     map[string]any
	Shown    string  // as offered: "bash: git status"
	Prior    float64 // the candidate's weight before d1
	P        float64 // d1's probability
	Seen     int     // times this exact call succeeded in the project (0: not a project call)
}

// Options bound the search.
type Options struct {
	Templates int     // candidate templates (default 12)
	Variants  int     // concrete calls per template (default 3)
	Options   int     // calls d1 chooses among (default 16)
	Show      int     // calls offered (default 3)
	MinAny    float64 // d1's "any of these" below this: offer nothing (default 0.3)
	OwnWeight float64 // a project edge counts this many seed edges (default 20)
	// Guess: also make calls the project never made, from seed templates
	// with values from the context (offline evaluation only: live, the
	// guesses are mostly junk, and some change files).
	Guess bool
}

func (o Options) withDefaults() Options {
	if o.Templates == 0 {
		o.Templates = 12
	}
	if o.Variants == 0 {
		o.Variants = 3
	}
	if o.Options == 0 {
		o.Options = 16
	}
	if o.Show == 0 {
		o.Show = 3
	}
	if o.MinAny == 0 {
		o.MinAny = 0.3
	}
	if o.OwnWeight == 0 {
		o.OwnWeight = 20
	}
	return o
}

// cand is a candidate template and its weight.
type cand struct {
	t Template
	w float64
}

// Candidates are the templates likely to come next, by weight.
func (d *DB) Candidates(ctx context.Context, st State, o Options) ([]cand, error) {
	o = o.withDefaults()
	w := map[string]*cand{} // key: tool family shape
	add := func(t Template, x float64) {
		if t.Tool != "bash" || !Offerable(t.Tool, t.Family) {
			return // reads cost the LLM little to write; edits come from Edits
		}
		k := t.Tool + "\x00" + t.Family + "\x00" + t.Shape
		if c := w[k]; c != nil {
			c.w += x
			if !t.Seed && c.t.Seed {
				c.t.ID, c.t.Seed = t.ID, false // prefer the project's row
			}
			return
		}
		w[k] = &cand{t: t, w: x}
	}
	// the transitions out of the last call's template (by shape, so the
	// seed's own ids do not matter), then out of its family
	var last *Step
	if n := len(st.Steps); n > 0 {
		last = &st.Steps[n-1]
	}
	for _, src := range d.sources() {
		scale := 1.0
		if src == "main" {
			scale = o.OwnWeight
		}
		var rows []weighted
		var err error
		if last == nil {
			rows, err = d.next(ctx, src, `e.prev = 0`, nil, o.Templates*2)
		} else {
			rows, err = d.next(ctx, src, `p.tool = ? AND p.family = ? AND p.shape = ?`, []any{last.Call.Tool, last.Call.Family, last.Call.Shape}, o.Templates*2)
			if err == nil && total(rows) < 20 {
				var fam []weighted
				fam, err = d.next(ctx, src, `p.tool = ? AND p.family = ?`, []any{last.Call.Tool, last.Call.Family}, o.Templates*2)
				for i := range fam {
					fam[i].w *= 0.3 // backing off counts for less
				}
				rows = append(rows, fam...)
			}
		}
		if err != nil {
			return nil, err
		}
		tot := total(rows)
		for _, r := range rows {
			r.t.Seed = src == "seed"
			add(r.t, scale*r.w/max(tot, 1))
		}
	}
	// at a turn's start, what earlier requests like this one began with
	if last == nil {
		for _, src := range d.sources() {
			rows, err := d.firstCalls(ctx, src, st.Request, o.Templates)
			if err != nil {
				return nil, err
			}
			tot := total(rows)
			for _, r := range rows {
				r.t.Seed = src == "seed"
				add(r.t, 2*r.w/max(tot, 1))
			}
		}
	}
	out := make([]cand, 0, len(w))
	for _, c := range w {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].w != out[j].w {
			return out[i].w > out[j].w
		}
		return out[i].t.Shape < out[j].t.Shape
	})
	if len(out) > o.Templates {
		out = out[:o.Templates]
	}
	return out, nil
}

type weighted struct {
	t Template
	w float64
}

func total(rs []weighted) float64 {
	s := 0.0
	for _, r := range rs {
		s += r.w
	}
	return s
}

func (d *DB) sources() []string {
	if d.seed {
		return []string{"main", "seed"}
	}
	return []string{"main"}
}

// next is the templates that followed the templates matching where.
func (d *DB) next(ctx context.Context, src, where string, args []any, limit int) ([]weighted, error) {
	q := fmt.Sprintf(`SELECT t.id, t.tool, t.shape, t.family, t.category, t.seen, t.shown, t.taken, t.edited, sum(e.n) AS n
		FROM %[1]s.edge e JOIN %[1]s.template t ON t.id = e.next LEFT JOIN %[1]s.template p ON p.id = e.prev
		WHERE %[2]s GROUP BY t.id ORDER BY n DESC LIMIT %[3]d`, src, where, limit)
	return d.weighted(ctx, q, args...)
}

var ftsWord = regexp.MustCompile(`[A-Za-z][A-Za-z0-9_]{2,}`)

// firstCalls is the first calls of earlier requests sharing words with
// request.
func (d *DB) firstCalls(ctx context.Context, src, request string, limit int) ([]weighted, error) {
	var terms []string
	seen := map[string]bool{}
	for _, w := range ftsWord.FindAllString(request, -1) {
		lw := strings.ToLower(w)
		if !seen[lw] && !stop[lw] {
			seen[lw] = true
			terms = append(terms, `"`+lw+`"`)
		}
		if len(terms) == 12 {
			break
		}
	}
	if len(terms) == 0 {
		return nil, nil
	}
	q := fmt.Sprintf(`SELECT t.id, t.tool, t.shape, t.family, t.category, t.seen, t.shown, t.taken, t.edited, count(*) AS n
		FROM (SELECT rowid FROM %[1]s.request_fts WHERE request_fts MATCH ? ORDER BY rank LIMIT 50) f
		JOIN %[1]s.request r ON r.id = f.rowid JOIN %[1]s.template t ON t.id = r.first
		GROUP BY t.id ORDER BY n DESC LIMIT %[2]d`, src, limit)
	return d.weighted(ctx, q, strings.Join(terms, " OR "))
}

var stop = map[string]bool{"the": true, "and": true, "for": true, "this": true, "that": true, "with": true, "what": true, "can": true,
	"you": true, "are": true, "how": true, "please": true, "from": true, "into": true, "all": true, "out": true, "use": true, "should": true}

func (d *DB) weighted(ctx context.Context, q string, args ...any) ([]weighted, error) {
	rows, err := d.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []weighted
	for rows.Next() {
		var r weighted
		var n int
		if err := rows.Scan(&r.t.ID, &r.t.Tool, &r.t.Shape, &r.t.Family, &r.t.Category, &r.t.Seen, &r.t.Shown, &r.t.Taken, &r.t.Edited, &n); err != nil {
			return nil, err
		}
		r.w = float64(n)
		out = append(out, r)
	}
	return out, rows.Err()
}

// instances are this project's concrete calls of a template, most used
// first.
type instance struct {
	vals []string
	seen int
}

func (d *DB) instances(ctx context.Context, t Template, limit int) ([]instance, error) {
	if t.Seed {
		// the project's row for the same template, if any
		err := d.db.QueryRowContext(ctx, `SELECT id FROM template WHERE tool = ? AND family = ? AND shape = ?`, t.Tool, t.Family, t.Shape).Scan(&t.ID)
		if err == sql.ErrNoRows {
			return nil, nil
		} else if err != nil {
			return nil, err
		}
	}
	rows, err := d.db.QueryContext(ctx, `SELECT vals, seen FROM instance WHERE template = ? ORDER BY seen DESC, last_used DESC LIMIT ?`, t.ID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []instance
	for rows.Next() {
		var s string
		var n int
		if err := rows.Scan(&s, &n); err != nil {
			return nil, err
		}
		var vs []string
		if json.Unmarshal([]byte(s), &vs) == nil {
			out = append(out, instance{vs, n})
		}
	}
	return out, rows.Err()
}

var (
	outPath  = regexp.MustCompile(`(?m)(?:^|[\s'"(=:])((?:\.{0,2}/)?[\w@.+-]+(?:/[\w@.+-]+)*\.[A-Za-z][\w]{0,7})(?::\d+)?`)
	reqQuote = regexp.MustCompile("[\"'`]([^\"'`\n]{1,80})[\"'`]")
	reqIdent = regexp.MustCompile(`\b[A-Za-z_][\w.-]*[A-Za-z0-9_]\b`)
)

// values proposes values for each hole type from the context, best first.
func values(st State) map[string][]string {
	v := map[string][]string{}
	push := func(typ, s string) {
		s = strings.TrimSpace(s)
		if s == "" || len(s) > 300 {
			return
		}
		for _, x := range v[typ] {
			if x == s {
				return
			}
		}
		v[typ] = append(v[typ], s)
	}
	// the last calls' own values, latest first
	for i := len(st.Steps) - 1; i >= 0 && i >= len(st.Steps)-3; i-- {
		s := st.Steps[i]
		hs := Holes(s.Call.Shape)
		for j, val := range s.Call.Values {
			if j < len(hs) {
				push(hs[j], val)
			}
		}
	}
	// paths in this turn's outputs, the latest output first
	for i := len(st.Steps) - 1; i >= 0 && i >= len(st.Steps)-8; i-- {
		out := clipText(st.Steps[i].Out, 6000)
		if d := strings.TrimRight(st.Dir, "/"); d != "" && d != "/" {
			out = strings.ReplaceAll(out, d+"/", "")
		}
		for _, m := range outPath.FindAllStringSubmatch(out, 60) {
			p := strings.TrimPrefix(m[1], "./")
			if strings.HasPrefix(p, "a/") || strings.HasPrefix(p, "b/") {
				p = p[2:] // a diff's a/ and b/ sides
			}
			push("path", p)
		}
	}
	// the request's quoted strings and identifiers
	for _, m := range reqQuote.FindAllStringSubmatch(st.Request, -1) {
		push("str", "'"+strings.ReplaceAll(m[1], "'", `'\''`)+"'")
		push("arg", m[1])
	}
	for _, w := range reqIdent.FindAllString(st.Request, -1) {
		lw := strings.ToLower(w)
		if stop[lw] || len(w) < 3 {
			continue
		}
		if strings.ContainsAny(w, "./") {
			push("path", w)
		}
		if strings.ContainsAny(w, "_.") || hasUpperInside(w) {
			push("arg", w) // identifiers first
		}
	}
	return v
}

func hasUpperInside(w string) bool {
	for i, r := range w {
		if i > 0 && r >= 'A' && r <= 'Z' {
			return true
		}
	}
	return false
}

// Concrete fills the candidates' holes: this project's earlier calls of
// the template first, then values from the context.
func (d *DB) Concrete(ctx context.Context, st State, cs []cand, o Options) ([]Suggestion, error) {
	o = o.withDefaults()
	vals := values(st)
	var out []Suggestion
	seen := map[string]bool{}
	// a file read this turn is not offered again (unless it changed since)
	for _, s := range st.Steps {
		switch s.Tool {
		case "read":
			seen[Show("read", s.Args)] = true
		case "edit", "write":
			p, _ := s.Args["filePath"].(string)
			delete(seen, "read: "+p)
		}
	}
	addCall := func(c cand, vs []string) {
		args := ArgsOf(c.t.Tool, c.t.Shape, vs)
		if args == nil {
			return
		}
		sh := Show(c.t.Tool, args)
		if seen[sh] {
			return
		}
		seen[sh] = true
		out = append(out, Suggestion{Template: c.t, Tool: c.t.Tool, Args: args, Shown: sh, Prior: c.w})
	}
	for _, c := range cs {
		holes := Holes(c.t.Shape)
		n := 0
		inst, err := d.instances(ctx, c.t, o.Variants)
		if err != nil {
			return nil, err
		}
		for _, in := range inst {
			if len(in.vals) == len(holes) {
				before := len(out)
				addCall(c, in.vals)
				if len(out) > before {
					out[before].Seen = in.seen
				}
				n++
			}
		}
		if !o.Guess {
			continue // only calls this project made (the cache proper)
		}
		if len(holes) == 0 {
			if n == 0 {
				addCall(c, nil)
			}
			continue
		}
		before := holeContexts(c.t.Shape)
		if len(holes) == 1 {
			// one hole: its best values
			cand := vals[holes[0]]
			if holes[0] == "path" && c.t.Tool == "read" {
				cand = append(append([]string(nil), cand...), vals["arg"]...)
			}
			if holes[0] == "script" {
				continue
			}
			limit := o.Variants
			if c.t.Tool == "read" {
				limit = 2 * o.Variants
			}
			for _, v := range cand {
				if n >= limit {
					break
				}
				if c.t.Tool == "read" && "read "+kind(v) != c.t.Family {
					continue // a .go file is read by the read .go template
				}
				if !fits(before[0], v) {
					continue
				}
				before := len(out)
				addCall(c, []string{v})
				if len(out) > before {
					n++
				}
			}
			continue
		}
		// all holes from the context: the best values, then each hole's
		// second-best in turn
		// each hole takes a value of its own type that fits where it is,
		// and no value fills two holes
		fill := make([]string, len(holes))
		ok := true
		used := map[string]bool{}
		next := func(i int, h string, skip string) string {
			for _, v := range vals[h] {
				if !used[v] && v != skip && fits(before[i], v) {
					return v
				}
			}
			return ""
		}
		for i, h := range holes {
			if h == "script" {
				ok = false
				break
			}
			if fill[i] = next(i, h, ""); fill[i] == "" {
				ok = false
				break
			}
			used[fill[i]] = true
		}
		if !ok {
			continue
		}
		addCall(c, fill)
		for i, h := range holes {
			if n >= o.Variants {
				break
			}
			alt := append([]string(nil), fill...)
			if alt[i] = next(i, h, fill[i]); alt[i] == "" {
				continue
			}
			addCall(c, alt)
			n++
		}
	}
	if len(out) > o.Options {
		out = out[:o.Options]
	}
	return out, nil
}

// holeContexts is, for each hole of a shape, the literal text before it
// (back to the previous hole).
func holeContexts(shape string) []string {
	var out []string
	prev := 0
	for _, m := range holeRe.FindAllStringIndex(shape, -1) {
		out = append(out, shape[prev:m[0]])
		prev = m[1]
	}
	return out
}

// fits: a value can go where a hole is. A cd takes a directory, not a file.
func fits(before, v string) bool {
	b := strings.TrimRight(before, " ")
	if strings.HasSuffix(b, "cd") && (b == "cd" || strings.HasSuffix(b, " cd") || strings.HasSuffix(b, "&&cd") || strings.HasSuffix(b, ";cd")) {
		return path.Ext(v) == "" || strings.HasSuffix(v, "/")
	}
	return true
}

// ArgsOf is a template's call with values in its holes.
func ArgsOf(tool, shape string, vs []string) map[string]any {
	switch tool {
	case "bash":
		return map[string]any{"command": Fill(shape, vs)}
	case "read":
		if len(vs) != 1 {
			return nil
		}
		return map[string]any{"filePath": vs[0]}
	}
	return nil // edit and write are not suggested from templates
}

// Show is a call as offered: "bash: git status", "read: src/a.go".
func Show(tool string, args map[string]any) string {
	switch tool {
	case "bash":
		c, _ := args["command"].(string)
		return "bash: " + c
	case "read":
		p, _ := args["filePath"].(string)
		return "read: " + p
	case "edit":
		return showEdit(args)
	}
	b, _ := json.Marshal(args)
	return tool + ": " + string(b)
}

// Rank asks d1 which of the calls should come next, in one request: a
// choice among them, and whether any of them should. It returns the calls
// by probability, and the probability that one of them is right.
func Rank(ctx context.Context, m decide.Model, st State, sugs []Suggestion) ([]Suggestion, float64, time.Duration, error) {
	if len(sugs) == 0 {
		return nil, 0, 0, nil
	}
	start := time.Now()
	crit := map[string]any{}
	byKey := map[string]int{}
	for i, s := range sugs {
		k := clipText(s.Shown, 240)
		if _, dup := byKey[k]; dup {
			continue
		}
		byKey[k] = i
		crit[k] = nil
	}
	state := map[string]any{"request": clipText(st.Request, 1500)}
	if n := len(st.Steps); n > 0 {
		var calls []any
		for _, s := range st.Steps[max(0, n-4):] {
			calls = append(calls, clipText(Show(s.Tool, s.Args), 200))
		}
		state["calls_so_far"] = calls
		state["last_output"] = clipText(st.Steps[n-1].Out, 1500)
	}
	var keys []string
	for k := range crit {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	opts := make([]any, len(keys))
	for i, k := range keys {
		opts[i] = k
	}
	state["options"] = opts
	qs := map[string]any{
		"next": map[string]any{"type": "choice",
			"instructions": "Which of these tool calls is the assistant's next step toward what `request` asks for?",
			"criteria":     crit},
		"any": map[string]any{"type": "noul",
			"instructions": "Is one of `options` a call the assistant would make next for `request`, given `calls_so_far` and `last_output`?",
			"criteria": map[string]any{
				"true":  "one option is the call that naturally comes next",
				"false": "the next step is something none of the options does"}},
	}
	ans, err := m.Ask(ctx, state, qs)
	if err != nil {
		return nil, 0, 0, err
	}
	pAny := 0.0
	if a, ok := ans.Raw["any"].(map[string]any); ok {
		pAny, _ = a["noul"].(float64)
	}
	if q, ok := ans.Raw["next"].(map[string]any); ok {
		if ps, ok := q["probabilities"].(map[string]any); ok {
			for k, v := range ps {
				if i, ok := byKey[k]; ok {
					f, _ := v.(float64)
					sugs[i].P = f
				}
			}
		}
	}
	sort.SliceStable(sugs, func(i, j int) bool { return sugs[i].P > sugs[j].P })
	return sugs, pAny, time.Since(start), nil
}
