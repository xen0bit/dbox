package agent

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/xen0bit/dbox/internal/lib"
	"github.com/xen0bit/dbox/internal/trace"
)

// record remembers a request the LLM did, without the LLM: the steps that
// worked become a procedure (failed commands dropped), behind a gate that
// lets in the same request, in any wording, and nothing else. Its reply
// shows each step's fresh output wherever the LLM's reply quoted it.
// It must pass the same replay as an authored procedure before it is kept,
// and like any new procedure its first results are checked (Config.Trust).
// Recall is the floor of learning: what worked once is never lost because
// the LLM could not write a general procedure for it.
func (a *Agent) record(ctx context.Context, t *turn, reply string) error {
	p, err := recorded(t, reply)
	if err != nil {
		return err
	}
	if probs := lib.Lint(p, t.task); len(probs) > 0 {
		return errors.New("lint: " + strings.Join(probs, "; "))
	}
	fb, err := a.replayOriginal(ctx, t, p, reply)
	if err != nil {
		return err
	}
	if fb != "" {
		a.Trace.Add(trace.Record{Kind: KindAuthor, Turn: a.turn, Outcome: "record rejected", Text: fb})
		return errors.New("replay: " + firstLine(fb))
	}
	p.Version = "v01"
	p.Name = a.freeName(p.Name)
	if err := lib.Save(a.Library, p); err != nil {
		return err
	}
	a.Trace.Add(trace.Record{Kind: KindAuthor, Turn: a.turn, Outcome: "recorded " + p.Name + "@" + p.Version, Text: p.Path})
	a.emit("learn", "remembered "+p.Name+" (the same request, in any wording, is now served by d1)", 1)
	return nil
}

// recordGate lets in the request it was recorded from, reworded, and
// rejects other names, values or amounts: the procedure has no inputs.
func recordGate(task string) lib.Node {
	return lib.Node{
		Noul: fmt.Sprintf("Does the request ask for exactly what this earlier request asked: %q?", task),
		Yes:  "it asks for the same thing, perhaps in other words",
		No:   "it asks for something else, or for the same kind of thing with another name, value or amount",
	}
}

var slugRe = regexp.MustCompile(`[^a-z0-9]+`)

func recorded(t *turn, reply string) (*lib.Procedure, error) {
	var nodes []lib.Node
	out := map[string]string{} // node id -> its output when the LLM ran it
	var ids []string
	for _, s := range t.steps {
		if s.Src != "llm" || s.Code != 0 {
			continue
		}
		id := fmt.Sprintf("dbox_out_%d", len(nodes)+1)
		switch s.Tool {
		case "run":
			nodes = append(nodes, lib.Node{ID: id, Run: s.Args})
		case "read":
			nodes = append(nodes, lib.Node{ID: id, Read: s.Args})
		case "write":
			if s.Path == "" {
				return nil, errors.New("a write without its edit")
			}
			nodes = append(nodes, lib.Node{ID: id, Write: &lib.WriteSpec{Path: s.Path, Old: s.Old, New: s.New}})
			continue
		default:
			continue
		}
		out[id] = strings.TrimSpace(s.Out)
		ids = append(ids, id)
	}
	if strings.TrimSpace(reply) == "" {
		return nil, errors.New("no reply")
	}
	// the reply, with each quoted output replaced by its node, latest first
	tmpl := reply
	quoted := false
	for i := len(ids) - 1; i >= 0; i-- {
		if o := out[ids[i]]; len(o) >= 2 && strings.Contains(tmpl, o) {
			tmpl = strings.ReplaceAll(tmpl, o, "{"+ids[i]+"}")
			quoted = true
		}
	}
	if !quoted && len(ids) > 0 && !hasWrite(nodes) {
		// the reply restates what it looked at in its own words, which may
		// not hold next time: show the last output itself
		tmpl = "{" + ids[len(ids)-1] + "}"
	}
	nodes = append(nodes, lib.Node{Reply: tmpl})
	words := strings.Fields(slugRe.ReplaceAllString(strings.ToLower(t.task), " "))
	if len(words) > 6 {
		words = words[:6]
	}
	name := "recall-" + strings.Join(words, "-")
	if len(name) > 48 {
		name = strings.TrimRight(name[:48], "-")
	}
	if len(words) == 0 {
		name = "recall-request"
	}
	return &lib.Procedure{Name: name, Author: "recorded", Examples: []string{t.task},
		Note:  "Recorded from what the LLM did; serves the same request, reworded.",
		Entry: []lib.Node{recordGate(t.task)}, Nodes: nodes}, nil
}

func hasWrite(nodes []lib.Node) bool {
	for _, n := range nodes {
		if n.Write != nil {
			return true
		}
	}
	return false
}
