package agent

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/xen0bit/dbox/internal/lib"
)

// The author writes procedures as JSON constrained by procSchema (the
// server enforces it while generating), so a procedure cannot be malformed;
// it is stored as YAML (lib.Procedure). Every node has a kind and, for most
// kinds, one text: the question, the command, the path or the template.

type specGate struct {
	Question string `json:"question"`
	Yes      string `json:"yes"`
	No       string `json:"no"`
}

type specNode struct {
	Kind    string    `json:"kind"`
	ID      string    `json:"id"`
	Text    string    `json:"text,omitempty"`
	Options *specOpts `json:"options,omitempty"`
	Present string    `json:"present,omitempty"`
	Yes     string    `json:"yes,omitempty"`
	No      string    `json:"no,omitempty"`
	See     []string  `json:"see,omitempty"`
	Each    string    `json:"each,omitempty"`
	Path    string    `json:"path,omitempty"`
	Old     string    `json:"old,omitempty"`
	New     string    `json:"new,omitempty"`
}

type specOpts struct {
	Command string `json:"command,omitempty"`
	LinesOf string `json:"lines_of,omitempty"`
}

type spec struct {
	Name       string     `json:"name"`
	Examples   []string   `json:"examples"`
	NearMisses []string   `json:"near_misses"`
	Entry      []specGate `json:"entry"`
	Nodes      []specNode `json:"nodes"`
}

var nodeKinds = []string{"choice", "noul", "span", "read", "run", "write", "reply", "llm"}

func str() map[string]any { return map[string]any{"type": "string"} }

// strN is a string of at most n characters: generation stops a runaway
// string (a command repeating itself) instead of running out of tokens.
func strN(n int) map[string]any { return map[string]any{"type": "string", "maxLength": n} }

var gateSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"question": strN(240), "yes": strN(200), "no": strN(200),
	},
	"required":             []string{"question", "yes", "no"},
	"additionalProperties": false,
}

// nodeSchema has one branch per kind, kind first, each with every field
// that kind needs required: the server's grammar fixes property order, so
// optional fields are easy to skip past and cannot be gone back to.
func nodeSchema() map[string]any {
	branch := func(kind string, props map[string]any, required ...string) map[string]any {
		ps := map[string]any{"kind": map[string]any{"const": kind}, "id": map[string]any{"type": "string", "pattern": "^[a-z][a-z0-9_]{0,30}$"}}
		for k, v := range props {
			ps[k] = v
		}
		return map[string]any{"type": "object", "properties": ps, "required": append([]string{"kind", "id"}, required...), "additionalProperties": false}
	}
	each := strN(32)
	opts := map[string]any{"anyOf": []any{
		map[string]any{"type": "object", "properties": map[string]any{"command": strN(240)}, "required": []string{"command"}, "additionalProperties": false},
		map[string]any{"type": "object", "properties": map[string]any{"lines_of": strN(32)}, "required": []string{"lines_of"}, "additionalProperties": false},
	}}
	return map[string]any{"anyOf": []any{
		branch("choice", map[string]any{"text": strN(300), "options": opts, "present": strN(240), "yes": strN(200), "no": strN(200), "each": each}, "text", "options", "present", "yes", "no"),
		branch("noul", map[string]any{"text": strN(300), "yes": strN(200), "no": strN(200)}, "text", "yes", "no"),
		branch("span", map[string]any{"text": strN(300), "see": map[string]any{"type": "array", "items": strN(32), "maxItems": 6}}, "text"),
		branch("read", map[string]any{"text": strN(200), "each": each}, "text"),
		branch("run", map[string]any{"text": strN(240), "each": each}, "text"),
		branch("write", map[string]any{"path": strN(200), "old": strN(1500), "new": strN(1500), "each": each}, "path", "old", "new"),
		branch("reply", map[string]any{"text": strN(600), "each": each}, "text"),
		branch("llm", map[string]any{"text": strN(400)}, "text"),
	}}
}

var procSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"name":        map[string]any{"type": "string", "pattern": "^[a-z0-9][a-z0-9-]{1,48}$"},
		"examples":    map[string]any{"type": "array", "items": strN(200), "minItems": 3, "maxItems": 6},
		"near_misses": map[string]any{"type": "array", "items": strN(200), "minItems": 2, "maxItems": 4},
		"entry":       map[string]any{"type": "array", "items": gateSchema, "minItems": 1, "maxItems": 3},
		"nodes":       map[string]any{"type": "array", "minItems": 2, "maxItems": 10, "items": nodeSchema()},
	},
	"required":             []string{"name", "examples", "near_misses", "entry", "nodes"},
	"additionalProperties": false,
}

// toProcedure converts the author's JSON; errors name the field.
func (s spec) toProcedure() (*lib.Procedure, []string) {
	p := &lib.Procedure{Name: s.Name, Version: "v01", Examples: s.Examples, NotExamples: s.NearMisses}
	var errs []string
	for _, g := range s.Entry {
		p.Entry = append(p.Entry, lib.Node{Noul: g.Question, Yes: g.Yes, No: g.No})
	}
	for i, n := range s.Nodes {
		where := fmt.Sprintf("nodes[%d] (%s)", i, n.ID)
		ln := lib.Node{ID: n.ID, See: n.See, Each: n.Each, Present: n.Present}
		needText := func() {
			if n.Text == "" {
				errs = append(errs, where+": a "+n.Kind+" node needs text")
			}
		}
		switch n.Kind {
		case "choice":
			needText()
			ln.Choice, ln.Yes, ln.No = n.Text, n.Yes, n.No // yes/no: present's criteria
			switch o := n.Options; {
			case o == nil || o.Command == "" && o.LinesOf == "":
				errs = append(errs, where+": a choice needs options: {command} or {lines_of: an earlier node id}")
			case o.Command != "" && o.LinesOf != "":
				errs = append(errs, where+": give options.command or options.lines_of, not both")
			case o.LinesOf != "":
				ln.Options = &lib.Options{LinesOf: o.LinesOf}
			default:
				ln.Options = &lib.Options{Run: o.Command}
			}
		case "noul":
			needText()
			ln.Noul, ln.Yes, ln.No = n.Text, n.Yes, n.No
		case "span":
			needText()
			ln.Span = n.Text
		case "read":
			needText()
			ln.Read = n.Text
		case "run":
			needText()
			ln.Run = n.Text
		case "write":
			if n.Path == "" || n.Old == "" {
				errs = append(errs, where+": a write needs path, old and new")
			}
			ln.Write = &lib.WriteSpec{Path: n.Path, Old: n.Old, New: n.New}
		case "reply":
			needText()
			ln.Reply = n.Text
		case "llm":
			needText()
			ln.LLM = n.Text
		}
		if n.Kind != "choice" && (n.Options != nil || n.Present != "") {
			errs = append(errs, where+": options and present belong to a choice")
		}
		if n.Kind != "noul" && n.Kind != "choice" && (n.Yes != "" || n.No != "") {
			errs = append(errs, where+": yes and no belong to a noul (or to a choice's present)")
		}
		p.Nodes = append(p.Nodes, ln)
	}
	return p, errs
}

// specOf is the JSON form of a stored procedure (shown to the author).
func specOf(p *lib.Procedure) spec {
	s := spec{Name: p.Name, Examples: p.Examples, NearMisses: p.NotExamples}
	for _, g := range p.Entry {
		s.Entry = append(s.Entry, specGate{g.Noul, g.Yes, g.No})
	}
	for _, n := range p.Nodes {
		sn := specNode{Kind: n.Kind(), ID: n.ID, See: n.See, Each: n.Each, Present: n.Present}
		switch sn.Kind {
		case "choice":
			sn.Text, sn.Yes, sn.No = n.Choice, n.Yes, n.No
			if n.Options != nil {
				sn.Options = &specOpts{Command: n.Options.Run, LinesOf: n.Options.LinesOf}
			}
		case "noul":
			sn.Text, sn.Yes, sn.No = n.Noul, n.Yes, n.No
		case "span":
			sn.Text = n.Span
		case "read":
			sn.Text = n.Read
		case "run":
			sn.Text = n.Run
		case "write":
			sn.Path, sn.Old, sn.New = n.Write.Path, n.Write.Old, n.Write.New
		case "reply":
			sn.Text = n.Reply
		case "llm":
			sn.Text = n.LLM
		}
		s.Nodes = append(s.Nodes, sn)
	}
	return s
}

func specJSON(p *lib.Procedure) string {
	b, _ := json.MarshalIndent(specOf(p), "", "  ")
	return string(b)
}

// parseSpec reads the author's JSON and lints the procedure.
func parseSpec(text, task, evidence string) (*lib.Procedure, []string) {
	var s spec
	if err := json.Unmarshal([]byte(text), &s); err != nil {
		if strings.Contains(err.Error(), "unexpected end") {
			tail := text
			if len(tail) > 300 {
				tail = tail[len(tail)-300:]
			}
			return nil, []string{"your answer was cut off before the JSON ended: it reached the length limit. Its last part was: " + tail + "\nKeep every text short; a command should list candidates simply (one path or glob), not repeat itself."}
		}
		return nil, []string{"the JSON does not parse: " + err.Error()}
	}
	p, errs := s.toProcedure()
	if len(errs) > 0 {
		return p, errs // lint would repeat them
	}
	return p, lib.LintWith(p, task, evidence)
}
