package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/xen0bit/dbox/internal/lib"
	"github.com/xen0bit/dbox/internal/llm"
	"github.com/xen0bit/dbox/internal/tools"
	"github.com/xen0bit/dbox/internal/trace"
)

const sameKindSystem = `A procedure for a small decision model was tried on a request and stopped partway; an assistant then handled the request itself. Decide whether the request is the same kind of request as the procedure's examples (the procedure should be fixed so it serves it too) or a different kind (the procedure's entry gates should have turned it away).`

var sameKindSchema = map[string]any{
	"type":                 "object",
	"properties":           map[string]any{"same_kind": map[string]any{"type": "boolean"}, "reason": str()},
	"required":             []string{"same_kind", "reason"},
	"additionalProperties": false,
}

// learnFromHandoff runs after a walk stopped partway and the LLM finished
// the request. Same kind: the procedure is fixed into its next version.
// Different kind: its gates are tightened, and the LLM's run becomes a new
// procedure.
func (a *Agent) learnFromHandoff(ctx context.Context, t *turn, reply string, p *lib.Procedure, why string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "Procedure:\n%s\n\nRequest: %s\nThe procedure %s.\n\nWhat the assistant did:\n", specJSON(p), t.task, why)
	for _, s := range t.steps {
		if s.Src == "llm" {
			fmt.Fprintf(&b, "- %s %s\n%s\n", s.Tool, s.Args, tools.Clip(s.Out, 6, 400))
		}
	}
	fmt.Fprintf(&b, "Reply: %s\n", tools.Clip(reply, 4, 400))
	start := time.Now()
	r, err := a.Author.ChatJSON(ctx, []llm.Msg{{Role: "system", Content: sameKindSystem}, {Role: "user", Content: b.String()}}, sameKindSchema, 0, 1, 300)
	if err != nil {
		return err
	}
	a.Trace.Add(trace.Record{Kind: trace.KindLLM, Turn: a.turn, MS: ms(start), Template: "same-kind", Text: r.Text, GenTokens: r.GenTokens})
	var v struct {
		Same bool `json:"same_kind"`
	}
	if err := json.Unmarshal([]byte(r.Text), &v); err != nil {
		return fmt.Errorf("same-kind: %w", err)
	}
	if v.Same {
		return a.author(ctx, t, reply, p, why)
	}
	if err := a.tightenGates(ctx, p, t.task); err != nil {
		a.emit("note", "gates: "+err.Error(), 0)
	}
	return a.author(ctx, t, reply, nil, "")
}

const gateSystem = `You write the entry gates of a procedure for a small decision model: yes/no questions that must all be yes for the requests the procedure serves, while at least one is no for other kinds of request. One judgment per question (no "or"/"and"), about the kind of request, never about one request's names or values; each gate has yes and no criteria, each a concrete situation.`

var gatesSchema = map[string]any{
	"type":                 "object",
	"properties":           map[string]any{"gates": map[string]any{"type": "array", "items": gateSchema, "minItems": 1, "maxItems": 3}},
	"required":             []string{"gates"},
	"additionalProperties": false,
}

// tightenGates rewrites p's entry gates so its examples still pass and
// task (with earlier not-examples) is turned away, checked with d1. One
// attempt: request wording often cannot separate kinds that differ only in
// the project, and a walk that stops is cheap.
func (a *Agent) tightenGates(ctx context.Context, p *lib.Procedure, task string) error {
	nots := append(append([]string{}, p.NotExamples...), task)
	var b strings.Builder
	cur, _ := json.Marshal(specOf(p).Entry)
	fmt.Fprintf(&b, "Current gates: %s\nRequests the procedure serves (gates must say yes):\n", cur)
	for _, ex := range p.Examples {
		fmt.Fprintf(&b, "- %s\n", ex)
	}
	b.WriteString("Requests of another kind (some gate must say no):\n")
	for _, n := range nots {
		fmt.Fprintf(&b, "- %s\n", n)
	}
	start := time.Now()
	r, err := a.Author.ChatJSON(ctx, []llm.Msg{{Role: "system", Content: gateSystem}, {Role: "user", Content: b.String()}}, gatesSchema, 0, 1, 600)
	if err != nil {
		return err
	}
	a.Trace.Add(trace.Record{Kind: trace.KindLLM, Turn: a.turn, MS: ms(start), Template: "gates", Text: r.Text, GenTokens: r.GenTokens})
	var v struct {
		Gates []specGate `json:"gates"`
	}
	if err := json.Unmarshal([]byte(r.Text), &v); err != nil {
		return fmt.Errorf("gates: %w", err)
	}
	q := *p
	q.Entry = nil
	for _, g := range v.Gates {
		q.Entry = append(q.Entry, lib.Node{Noul: g.Question, Yes: g.Yes, No: g.No})
	}
	var problems []string
	m := a.d1("lib:gate:" + p.Name)
	for i, ex := range p.Examples {
		if i == 4 {
			break
		}
		ok, err := lib.GatesPass(ctx, &q, ex, m)
		if err != nil {
			return err
		}
		if !ok {
			problems = append(problems, fmt.Sprintf("said no to %q, which the procedure serves", ex))
		}
	}
	for _, n := range nots {
		ok, err := lib.GatesPass(ctx, &q, n, m)
		if err != nil {
			return err
		}
		if ok {
			problems = append(problems, fmt.Sprintf("all said yes to %q, another kind", n))
		}
	}
	if len(problems) > 0 {
		a.Trace.Add(trace.Record{Kind: KindAuthor, Turn: a.turn, Outcome: "gates-rejected", Text: strings.Join(problems, "; ")})
		return fmt.Errorf("gates not tightened: %s", strings.Join(problems, "; "))
	}
	q.NotExamples = nots
	q.Parent, q.Version = p.Version, nextVersion(p.Version)
	q.Stats.Checked = 0
	if err := lib.Save(a.Library, &q); err != nil {
		return err
	}
	a.Trace.Add(trace.Record{Kind: KindAuthor, Turn: a.turn, Outcome: "gates " + q.Name + "@" + q.Version, Text: r.Text})
	return nil
}
