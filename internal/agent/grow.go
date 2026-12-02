package agent

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/xen0bit/dbox/internal/tmpl"
	"github.com/xen0bit/dbox/internal/trace"
)

// Growing the snippet store.
//
// When the LLM writes text that works (a command that exits 0, a reply),
// dbox tries to turn it into a reusable snippet so that next time the
// decision model can produce it alone:
//
//  1. induce: pieces of the text that also occur in a source the decision
//     model can read (the task, earlier outputs, the project's file list)
//     become holes; the rest stays literal;
//  2. generalise: if a learned snippet has the same token shape, the two
//     are anti-unified (differing pieces become holes), so the store learns
//     shapes rather than memorising commands;
//  3. describe: the LLM writes the `when` criterion and one question per
//     hole - the LLM authors the prompts the decision model is asked;
//  4. round trip: a snippet is admitted (or a generalisation accepted) only
//     if, on the state of every example it came from, the decision model
//     picks it and fills it back to that example's text.
//
// Learned snippets keep their examples and use counts; ones that keep
// failing are retired by the store.

// KindGrow is the trace record of an induction attempt.
const KindGrow = "grow"

var (
	tokenRE  = regexp.MustCompile(`[A-Za-z0-9_][A-Za-z0-9_.\-/]*[A-Za-z0-9_]|[A-Za-z0-9_]`)
	quotedRE = regexp.MustCompile(`'([^']{2,})'|"([^"]{2,})"`)
	// words never made holes: shell structure, not content
	shellWords = map[string]bool{"rg": true, "grep": true, "sed": true, "awk": true, "cat": true, "head": true, "tail": true, "wc": true,
		"find": true, "ls": true, "sort": true, "uniq": true, "xargs": true, "python3": true, "sh": true, "echo": true, "cut": true,
		"tr": true, "tree": true, "test": true, "cd": true, "true": true, "false": true, "print": true, "if": true, "then": true,
		"fi": true, "do": true, "done": true, "for": true, "in": true, "while": true, "import": true, "json": true, "sys": true, "open": true,
		"dev": true, "null": true, "work": true}
	sourceOrder = []string{"task", "latest_output", "outputs", "project_files"}
)

type span struct {
	lo, hi int
	from   []string
	value  string
}

// induce finds holes in text: maximal pieces that occur in a source.
func induce(text string, sources map[string]string, order []string) []span {
	return induceFor(text, sources, order, false)
}

// induceFor: prose=true (replies) keeps ordinary words from the task literal.
func induceFor(text string, sources map[string]string, order []string, prose bool) []span {
	type cand struct{ lo, hi int }
	var cands []cand
	for _, m := range quotedRE.FindAllStringSubmatchIndex(text, -1) {
		lo, hi := m[2], m[3]
		if lo < 0 {
			lo, hi = m[4], m[5]
		}
		cands = append(cands, cand{lo, hi})
	}
	for _, m := range tokenRE.FindAllStringIndex(text, -1) {
		cands = append(cands, cand{m[0], m[1]})
	}
	sort.SliceStable(cands, func(i, j int) bool {
		li, lj := cands[i].hi-cands[i].lo, cands[j].hi-cands[j].lo
		if li != lj {
			return li > lj
		}
		return cands[i].lo < cands[j].lo
	})
	taken := make([]bool, len(text))
	var out []span
	for _, c := range cands {
		v := text[c.lo:c.hi]
		if !contentToken(text, c.lo, v) {
			continue
		}
		free := true
		for i := c.lo; i < c.hi; i++ {
			free = free && !taken[i]
		}
		if !free {
			continue
		}
		from := findSource(v, sources, order)
		if from == nil || prose && from[0] == "task" && !nameLike(v) {
			continue
		}
		for i := c.lo; i < c.hi; i++ {
			taken[i] = true
		}
		out = append(out, span{c.lo, c.hi, from, v})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].lo < out[j].lo })
	return out
}

func contentToken(text string, lo int, v string) bool {
	if lo > 0 && text[lo-1] == '-' || strings.HasPrefix(v, "-") || shellWords[v] {
		return false
	}
	return len(v) >= 2 || v[0] >= '0' && v[0] <= '9'
}

// nameLike: a token that names or measures something (path, identifier,
// number, mixed case) rather than an ordinary word.
func nameLike(v string) bool {
	return strings.ContainsAny(v, "0123456789._/-") || strings.ToLower(v) != v && strings.ToUpper(v[:1])+v[1:] != v || strings.ToUpper(v) == v
}

// findSource names the first source holding v as a whole word; outputs
// count together (either output source may serve).
func findSource(v string, sources map[string]string, order []string) []string {
	for _, k := range order {
		if containsWord(sources[k], v) {
			switch k {
			case "latest_output", "outputs":
				return []string{"latest_output", "outputs"}
			}
			return []string{k}
		}
	}
	return nil
}

func containsWord(hay, needle string) bool {
	if hay == "" {
		return false
	}
	for i := 0; ; {
		j := strings.Index(hay[i:], needle)
		if j < 0 {
			return false
		}
		a, b := i+j, i+j+len(needle)
		if (a == 0 || !isWordByte(hay[a-1])) && (b == len(hay) || !isWordByte(hay[b])) {
			return true
		}
		i = a + 1
	}
}

func isWordByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// growSources flattens what the decision model could read into strings.
func (a *Agent) growSources(v tmpl.Views) map[string]string {
	src := map[string]string{"task": fmt.Sprint(v["task"]), "project_files": strings.Join(a.Files, "\n")}
	if steps, ok := v["steps"].([]Step); ok && len(steps) > 0 {
		src["latest_output"] = steps[len(steps)-1].Output
		var all []string
		for _, s := range steps[:len(steps)-1] {
			all = append(all, s.Output)
		}
		src["outputs"] = strings.Join(all, "\n")
	}
	return src
}

func clipSources(src map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range src {
		if len(v) > 4000 {
			v = v[:4000]
		}
		if v != "" {
			out[k] = v
		}
	}
	return out
}

// originViews rebuilds the views a stored example was written under.
func originViews(o *tmpl.Origin) tmpl.Views {
	v := tmpl.Views{"task": o.Sources["task"]}
	var steps []Step
	if s := o.Sources["outputs"]; s != "" {
		steps = append(steps, Step{Action: "run_command", Text: "(earlier command)", Output: s})
	}
	if s := o.Sources["latest_output"]; s != "" {
		steps = append(steps, Step{Action: "run_command", Text: "(latest command)", Output: s})
	}
	v["steps"] = steps
	if len(steps) > 0 {
		v["last"] = steps[len(steps)-1]
	}
	if f := o.Sources["project_files"]; f != "" {
		v["files"] = strings.Split(f, "\n")
	} else {
		v["files"] = []string{}
	}
	v["dirs"] = dirsOf(v["files"].([]string))
	v["thought"] = ""
	return v
}

// ---- templates as token sequences ----

var tmplTokRE = regexp.MustCompile(`\{h\d+\}|[A-Za-z0-9_][A-Za-z0-9_.\-/]*[A-Za-z0-9_]|[A-Za-z0-9_]|\s+|.`)

func isHole(t string) bool { return strings.HasPrefix(t, "{h") && strings.HasSuffix(t, "}") }

// antiUnify generalises a learned template with a new example text: same
// token count, differing content tokens become holes (at most two new).
func antiUnify(template, text string) (string, bool) {
	a, b := tmplTokRE.FindAllString(template, -1), tmplTokRE.FindAllString(text, -1)
	if len(a) != len(b) {
		return "", false
	}
	out := make([]string, len(a))
	newHoles, offset := 0, 0
	for i := range a {
		switch {
		case isHole(a[i]):
			out[i] = "{hole}"
		case a[i] == b[i]:
			out[i] = a[i]
		case tokenRE.MatchString(a[i]) && tokenRE.FindString(a[i]) == a[i] && tokenRE.FindString(b[i]) == b[i] &&
			contentToken(template, 0, a[i]) && contentToken(text, 0, b[i]):
			out[i] = "{hole}"
			newHoles++
		default:
			return "", false
		}
		offset += len(b[i])
	}
	if newHoles == 0 || newHoles > 2 {
		return "", false
	}
	n := 0
	for i := range out {
		if out[i] == "{hole}" {
			n++
			out[i] = fmt.Sprintf("{h%d}", n)
		}
	}
	return strings.Join(out, ""), true
}

// holeValues matches text against a template, returning each hole's value.
func holeValues(template, text string) (map[string]string, bool) {
	var names []string
	re := "^" + holeRE().ReplaceAllStringFunc(regexp.QuoteMeta(template), func(m string) string {
		names = append(names, strings.Trim(m, `\{}`))
		return "(.+?)"
	}) + "$"
	r, err := regexp.Compile(re)
	if err != nil {
		return nil, false
	}
	m := r.FindStringSubmatch(text)
	if m == nil {
		return nil, false
	}
	out := map[string]string{}
	for i, n := range names {
		out[n] = m[i+1]
	}
	return out, true
}

func holeRE() *regexp.Regexp { return regexp.MustCompile(`\\\{h\d+\\\}`) }

// Grow tries to learn from text the LLM wrote for purpose, given the views
// the decision model saw when it could not compose it. Outcomes are traced,
// never returned as errors.
func (a *Agent) Grow(ctx context.Context, ts *turnState, lib, purpose, text string, v tmpl.Views) {
	if a.Store == nil || !a.GrowOn || a.G == nil || strings.TrimSpace(text) == "" || len(text) > 400 || strings.ContainsAny(text, "{}") {
		return
	}
	rec := trace.Record{Kind: KindGrow, Turn: a.turn, Step: ts.step, Text: text, Role: lib}
	t0 := time.Now()
	defer func() { rec.MS = ms(t0); a.Trace.Add(rec) }()
	saved := ts.thought
	ts.thought = ""
	defer func() { ts.thought = saved }()

	src := a.growSources(v)
	origin := &tmpl.Origin{Task: src["task"], Text: text, Created: time.Now(), Session: a.Trace.Session, Sources: clipSources(src)}

	// 1. generalise an existing learned snippet?
	for _, l := range a.Store.Snippets(lib) {
		if l.Hidden {
			continue
		}
		g, ok := antiUnify(l.Template, text)
		if !ok {
			continue
		}
		origins := append(append([]*tmpl.Origin{}, l.Origins...), origin)
		sn, why := a.buildSnippet(ctx, ts, lib, purpose, g, origins)
		if sn == nil {
			rec.Outcome = "generalise " + l.ID + " rejected: " + why
			continue
		}
		if why := a.roundTrip(ctx, ts, lib, purpose, sn, origins, l.ID); why != "" {
			rec.Outcome = "generalise " + l.ID + " rejected: " + why
			continue
		}
		if err := a.Store.Replace(lib, l.ID, *sn); err != nil {
			rec.Outcome = "error: " + err.Error()
			return
		}
		rec.Snippet, rec.Outcome = g, fmt.Sprintf("generalised %s: %q -> %q when=%q", l.ID, l.Template, g, sn.When)
		a.emit("grow", "generalised "+lib+": "+g, 0)
		return
	}

	// 2. a new snippet from this example alone
	spans := induceFor(text, src, sourceOrder, lib == "reply")
	var b strings.Builder
	prev := 0
	for i, s := range spans {
		b.WriteString(text[prev:s.lo])
		fmt.Fprintf(&b, "{h%d}", i+1)
		prev = s.hi
	}
	b.WriteString(text[prev:])
	template := b.String()
	for _, l := range a.Store.Snippets(lib) {
		if l.Template != template {
			continue
		}
		// same shape seen again: a new example; re-describe from all examples
		origins := append(append([]*tmpl.Origin{}, l.Origins...), origin)
		if len(origins) > 6 {
			origins = origins[len(origins)-6:]
		}
		sn, why := a.buildSnippet(ctx, ts, lib, purpose, template, origins)
		if sn == nil {
			rec.Outcome = "re-describe " + l.ID + " rejected: " + why
			return
		}
		if why := a.roundTrip(ctx, ts, lib, purpose, sn, origins, l.ID); why != "" {
			rec.Outcome = "re-describe " + l.ID + " rejected: " + why
			return
		}
		if err := a.Store.Replace(lib, l.ID, *sn); err != nil {
			rec.Outcome = "error: " + err.Error()
			return
		}
		rec.Snippet, rec.Outcome = template, fmt.Sprintf("example added to %s (%d examples): when=%q", l.ID, len(origins), sn.When)
		a.emit("grow", "new example for "+lib+": "+template, 0)
		return
	}
	sn, why := a.buildSnippet(ctx, ts, lib, purpose, template, []*tmpl.Origin{origin})
	if sn == nil {
		rec.Outcome = "rejected: " + why
		return
	}
	rec.Snippet = template
	if why := a.roundTrip(ctx, ts, lib, purpose, sn, []*tmpl.Origin{origin}, ""); why != "" {
		rec.Outcome = "rejected: " + why
		return
	}
	if err := a.Store.Add(lib, *sn); err != nil {
		rec.Outcome = "rejected: " + err.Error()
		return
	}
	rec.Outcome = fmt.Sprintf("admitted: when=%q", sn.When)
	a.emit("grow", "learned "+lib+": "+template, 0)
}

// buildSnippet works out each hole's sources over all examples and has the
// LLM describe the snippet.
func (a *Agent) buildSnippet(ctx context.Context, ts *turnState, lib, purpose, template string, origins []*tmpl.Origin) (*tmpl.Snippet, string) {
	holes := map[string]tmpl.Hole{}
	var desc []string
	names := tmpl.Snippet{Template: template}.HoleNames()
	for _, name := range names {
		fromSet := map[string]bool{}
		var vals []string
		for i, o := range origins {
			vals0, ok := holeValues(template, o.Text)
			if !ok {
				return nil, "template does not match example " + fmt.Sprint(i+1)
			}
			val := vals0[name]
			from := findSource(val, o.Sources, sourceOrder)
			if from == nil {
				return nil, fmt.Sprintf("%s=%q is in no source of example %d", name, val, i+1)
			}
			for _, f := range from {
				fromSet[f] = true
			}
			vals = append(vals, fmt.Sprintf("`%s` (from %s)", val, sourceLabel(from[0])))
		}
		var from []string
		for _, k := range sourceOrder {
			if fromSet[k] {
				from = append(from, k)
			}
		}
		holes[name] = tmpl.Hole{From: from}
		// a file or directory name is chosen from the list, not copied
		if view := listKind(template, name, origins); view != "" {
			holes[name] = tmpl.Hole{Type: "choose", View: view}
		}
		desc = append(desc, fmt.Sprintf("%s was %s", name, strings.Join(vals, ", then ")))
	}
	var examples []string
	for _, o := range origins {
		examples = append(examples, fmt.Sprintf("Request: %s\nWritten: %s", o.Task, o.Text))
	}
	dv := tmpl.Views{"template": template, "examples": strings.Join(examples, "\n\n"), "holes_desc": strings.Join(desc, "\n"), "purpose": purpose, "library": lib}
	out, _, err := a.generate(ctx, ts, "describe", dv)
	if err != nil {
		return nil, err.Error()
	}
	when, asks := parseDescribe("when:"+out, len(names))
	if when == "" {
		return nil, "no description"
	}
	for name, h := range holes {
		if h.Ask = asks[name]; h.Ask == "" {
			return nil, "no question for " + name
		}
		holes[name] = h
	}
	return &tmpl.Snippet{Template: template, When: when, Holes: holes, Origins: origins}, ""
}

// listKind is "files" or "dirs" when every example's value for the hole is
// one of the project's files (or directories).
func listKind(template, name string, origins []*tmpl.Origin) string {
	kind := ""
	for _, o := range origins {
		vals, _ := holeValues(template, o.Text)
		val := strings.TrimPrefix(vals[name], "./")
		files := strings.Split(o.Sources["project_files"], "\n")
		k := ""
		if slices.Contains(files, val) {
			k = "files"
		} else if slices.Contains(dirsOf(files), strings.TrimSuffix(val, "/")) && !strings.HasSuffix(vals[name], "/") {
			k = "dirs"
		}
		if k == "" || (kind != "" && k != kind) {
			return ""
		}
		kind = k
	}
	return kind
}

func sourceLabel(k string) string {
	switch k {
	case "task":
		return "the request"
	case "project_files":
		return "the project's file list"
	}
	return "command output"
}

// roundTrip checks every example: recall, offered the candidate's examples
// next to every learned snippet's, does not send the request to another
// snippet; and fill reproduces the example's text from its state.
// replaceID names the learned snippet a generalisation would replace.
func (a *Agent) roundTrip(ctx context.Context, ts *turnState, lib, purpose string, sn *tmpl.Snippet, origins []*tmpl.Origin, replaceID string) string {
	act := a.Flow.Actions[map[string]string{"shell": "run_command", "reply": "reply"}[lib]]
	cand := *sn
	cand.ID, cand.Learned = "candidate", true
	library := &tmpl.Library{Name: lib}
	for _, s := range a.T.Library(lib, a.Store).Snippets {
		if s.ID != replaceID {
			library.Snippets = append(library.Snippets, s)
		}
	}
	library.Snippets = append(library.Snippets, cand)
	for i, o := range origins {
		v := originViews(o).With("purpose", purpose)
		if act.Recall != "" {
			id, p, err := a.recall(ctx, ts, act, library, v, nil)
			if err != nil {
				return err.Error()
			}
			if id != "candidate" {
				return fmt.Sprintf("example %d: recall chose %q (%.2f)", i+1, id, p)
			}
		}
		c, err := a.fill(ctx, ts, act, cand, purpose, v)
		if err != nil {
			return err.Error()
		}
		if normSpace(c.Text) != normSpace(o.Text) {
			return fmt.Sprintf("example %d: fill gave %q", i+1, c.Text)
		}
	}
	return ""
}

func parseDescribe(s string, n int) (string, map[string]string) {
	when := ""
	asks := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		k, v = strings.ToLower(strings.Trim(strings.TrimSpace(k), "-*` ")), strings.TrimSpace(v)
		if k == "when" && when == "" {
			when = v
		} else if strings.HasPrefix(k, "h") && v != "" {
			asks[k] = v
		}
	}
	return when, asks
}

func normSpace(s string) string { return strings.Join(strings.Fields(s), " ") }
