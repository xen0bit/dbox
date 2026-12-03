package lib

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,48}$`)
	wordRe = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]{2,}|\d+(?:\.\d+)*`)
	stop   = map[string]bool{"the": true, "and": true, "for": true, "what": true, "which": true, "with": true, "does": true, "how": true,
		"set": true, "use": true, "change": true, "make": true, "from": true, "into": true, "that": true, "this": true, "its": true,
		"whats": true, "when": true, "where": true, "who": true, "was": true, "are": true, "has": true, "have": true, "last": true,
		"new": true, "all": true, "any": true, "our": true, "your": true, "file": true, "files": true, "value": true}
)

// Lint checks an authored procedure before it is admitted. request is the
// request it was compiled from. Errors are phrased for the author to fix.
func Lint(p *Procedure, request string) []string { return LintWith(p, request, "") }

// LintWith is Lint with evidence: the text the original run saw (tool
// outputs). In replies, questions and new text a request word is flagged
// only when it is also in the evidence (a value or name from the project,
// not ordinary wording); commands, paths and old text are always checked.
func LintWith(p *Procedure, request, evidence string) []string {
	var errs []string
	add := func(f string, a ...any) { errs = append(errs, fmt.Sprintf(f, a...)) }
	if !nameRe.MatchString(p.Name) {
		add("procedure: name it with lowercase words joined by hyphens (got %q)", p.Name)
	}
	if len(p.Examples) < 3 && p.Author != "recorded" { // a recording serves one request: no variants
		add("examples: give at least 3 different requests of this kind (the original one plus variants with other names and values)")
	}
	if len(p.Entry) == 0 {
		add("entry: add at least one noul gate: a specific yes/no question that is yes only for requests of this kind")
	}
	for i, n := range p.Entry {
		if n.Kind() != "noul" {
			add("entry %d: entry gates must be noul questions", i+1)
		}
	}
	if len(p.Nodes) < 2 && p.Author != "recorded" { // a recording may be just its answer
		add("nodes: a procedure needs at least two nodes")
	} else if k := p.Nodes[len(p.Nodes)-1].Kind(); k != "reply" && k != "llm" {
		add("nodes: the last node must be a reply")
	}
	known := map[string]bool{"request": true}
	for i, n := range p.Nodes {
		where := fmt.Sprintf("nodes[%d] (%s)", i, n.ID)
		kinds := 0
		for _, set := range []bool{n.Choice != "", n.Noul != "", n.Span != "", n.Read != "", n.Run != "", n.Write != nil, n.Reply != "", n.LLM != ""} {
			if set {
				kinds++
			}
		}
		if kinds != 1 {
			add("%s: set exactly one of choice, noul, span, read, run, write, reply, llm", where)
		}
		ctx := map[string]bool{}
		for k := range known {
			ctx[k] = true
		}
		if n.Each != "" {
			if !known[n.Each] {
				add("%s: each: %q is not an earlier node", where, n.Each)
			}
			ctx["it"] = true
		}
		for _, s := range n.templates() {
			for _, m := range holeRe.FindAllStringSubmatch(s, -1) {
				// a recorded procedure's commands and reply are the LLM's
				// own text: braces in them are code, not holes (unknown
				// holes are left as written)
				if !ctx[m[1]] && p.Author != "recorded" {
					add("%s: {%s} is not an earlier node id", where, m[1])
				}
			}
		}
		for _, id := range n.See {
			if !known[id] {
				add("%s: see: %q is not an earlier node", where, id)
			}
		}
		if (n.Yes == "") != (n.No == "") {
			add("%s: give both yes: and no: (each a concrete situation), or neither", where)
		}
		if n.Kind() == "choice" && n.Yes != "" && n.Present == "" {
			add("%s: on a choice, yes: and no: are the criteria of present:, so give present: too", where)
		}
		if n.Present != "" && n.Kind() != "choice" {
			add("%s: present: goes with a choice", where)
		}
		if n.Kind() == "choice" {
			switch {
			case n.Options == nil:
				add("%s: a choice needs options (run: a command whose output lines are the options, or lines_of: an earlier node)", where)
			case len(n.Options.List) > 0:
				add("%s: options must come from the project (options: {run: '<command listing them>'} or options: {lines_of: <earlier id>}), not a written list", where)
			case n.Options.LinesOf != "" && !known[n.Options.LinesOf]:
				add("%s: lines_of: %q is not an earlier node id. lines_of names an earlier node whose value's lines become the options; to choose among values in the project, first add a run node that lists them (for example id: envs, run: 'ls config'), then lines_of: envs", where, n.Options.LinesOf)
			}
		}
		if n.ID != "" {
			if known[n.ID] {
				add("%s: id used twice", where)
			}
			known[n.ID] = true
		}
	}
	// A value that only this request mentions (no other example does) varies
	// between requests of this kind: it must be decided, not written into a
	// tool step or the reply.
	varies := map[string]bool{}
	reqWords := strings.Join(words(request), " ")
	for _, w := range words(request) {
		other := false
		for _, ex := range p.Examples {
			// a rewording of the request itself is not another request
			if strings.Join(words(ex), " ") != reqWords && containsWord(ex, w) {
				other = true
				break
			}
		}
		if !other {
			varies[w] = true
		}
	}
	for i, n := range p.Nodes {
		k := n.Kind()
		if k != "read" && k != "run" && k != "write" && k != "reply" && k != "choice" || p.Author == "recorded" {
			continue // a recording serves its one request: its values are meant to be fixed
		}
		strict := []string{n.Read, n.Run}
		loose := []string{n.Reply, n.Choice, n.Present}
		if n.Write != nil {
			strict = append(strict, n.Write.Path, n.Write.Old)
			loose = append(loose, n.Write.New)
		}
		if n.Options != nil {
			strict = append(strict, n.Options.Run)
		}
		for j, s := range append(strict, loose...) {
			lit := holeRe.ReplaceAllString(s, " ")
			for w := range varies {
				if j >= len(strict) && evidence != "" && !containsWord(evidence, w) {
					continue
				}
				if containsWord(lit, w) {
					add("node %d: %q comes from this one request; decide it with a span or choice node and use {id} instead of writing it", i+1, w)
				}
			}
		}
	}
	return errs
}

func (n *Node) templates() []string {
	out := []string{n.Choice, n.Noul, n.Span, n.Read, n.Run, n.Reply, n.LLM, n.Yes, n.No, n.Present}
	if n.Write != nil {
		out = append(out, n.Write.Path, n.Write.Old, n.Write.New)
	}
	if n.Options != nil {
		out = append(out, n.Options.Run)
	}
	return out
}

func words(s string) []string {
	var out []string
	seen := map[string]bool{}
	for _, w := range wordRe.FindAllString(s, -1) {
		lw := strings.ToLower(w)
		if !stop[lw] && !seen[lw] {
			seen[lw] = true
			out = append(out, lw)
		}
	}
	return out
}

func containsWord(s, w string) bool {
	re := regexp.MustCompile(`(?i)(^|[^A-Za-z0-9_.])` + regexp.QuoteMeta(w) + `($|[^A-Za-z0-9_])`)
	return re.MatchString(s)
}
