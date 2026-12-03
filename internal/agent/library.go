package agent

import (
	"context"
	"fmt"
	"strings"

	"github.com/xen0bit/dbox/internal/lib"
	"github.com/xen0bit/dbox/internal/trace"
)

// run does one request: a procedure from the library when one fits and d1
// can walk it, else the LLM; then, when the LLM did it, the library learns.
func (a *Agent) run(ctx context.Context, t *turn) (string, error) {
	if a.Library == "" {
		return a.loop(ctx, t)
	}
	procs, err := lib.Load(a.Library)
	if err != nil {
		return "", err
	}
	p, pr, pNone, err := lib.Recall(ctx, procs, t.task, a.d1("lib:recall"), 0.5)
	if err != nil {
		return "", err
	}
	var l learning
	if p == nil {
		l.miss = true
		a.Trace.Add(trace.Record{Kind: trace.KindHandoff, Turn: a.turn, Task: t.task, Outcome: "no procedure",
			Handoff: &trace.Handoff{Where: "lib:recall", Reason: fmt.Sprintf("no_procedure (best %.2f)", pr), Mode: "write"}})
	} else {
		a.emit("route", "procedure "+p.Name+"@"+p.Version, pr)
		r, err := lib.Walk(ctx, p, t.task, a.d1("lib:"+p.Name+"@"+p.Version), recTools{a: a, t: t, source: "d1"})
		if err != nil {
			return "", err
		}
		for _, e := range r.Events {
			a.emit("d1", fmt.Sprintf("%s %s %s", e.Node, e.Kind, firstLine(e.Value)), e.Prob)
		}
		p.Stats.Uses++
		if r.Done {
			// a served request is not added to the examples: a wrong serve
			// would make recall pick the procedure more readily next time
			trusted := a.Trust == 0 || p.Stats.Checked >= a.Trust
			spot := trusted && a.Trust > 0 && a.Spot > 0 && (p.Stats.OK+1)%a.Spot == 0
			if trusted && !spot {
				p.Stats.OK++
				if err := lib.Save(a.Library, p); err != nil {
					return "", err
				}
				t.outcome = "library"
				a.emit("reply", r.Reply, 0)
				return r.Reply, nil
			}
			v, err := a.verify(ctx, t, p, r)
			if err != nil {
				return "", err
			}
			switch v.verdict {
			case "correct":
				p.Stats.OK++
				p.Stats.Checked++
				if err := lib.Save(a.Library, p); err != nil {
					return "", err
				}
				t.outcome = "library-checked"
				a.emit("check", fmt.Sprintf("%s checked right (%d in a row)", p.Name, p.Stats.Checked), 1)
				a.emit("reply", r.Reply, 0)
				return r.Reply, nil
			case "wrong":
				p.Stats.Checked = 0
				p.Stats.Wrong++
				l.stuck, l.why = p, "it finished, but a check of its result against the project found it wrong: "+v.reason
				t.hint = "A quick attempt was checked and found wrong: " + v.reason
				a.emit("check", p.Name+" checked wrong: "+v.reason, 0)
			default:
				t.hint = ""
				a.emit("check", p.Name+": the check reached no verdict", 0)
			}
			if err := lib.Save(a.Library, p); err != nil {
				return "", err
			}
			a.Trace.Add(trace.Record{Kind: trace.KindHandoff, Turn: a.turn, Task: t.task, Outcome: "check " + v.verdict + ": " + v.reason,
				Handoff: &trace.Handoff{Where: "lib:" + p.Name + "/check", Reason: "check_" + v.verdict, Mode: "write"}})
			if err := a.W.Restore(ctx, t.snap); err != nil {
				return "", err
			}
			reply, err := a.loop(ctx, t)
			if err != nil {
				return "", err
			}
			if a.Learn && t.outcome == "replied" && l.stuck != nil {
				if err := a.learn(ctx, t, reply, l); err != nil {
					a.emit("note", "learning: "+err.Error(), 0)
				}
			}
			return reply, nil
		}
		if r.AtEntry {
			// its own gate says this is another kind of request; a near miss
			// when recall saw it as related, not merely ranked first
			l.miss = true
			if pr >= 0.25 && pr >= pNone/2 {
				l.near = p
			}
		} else {
			p.Stats.Handoffs++
			l.stuck, l.why = p, fmt.Sprintf("it stopped at node %q: %s", r.StuckAt, r.Why)
		}
		if err := lib.Save(a.Library, p); err != nil {
			return "", err
		}
		a.Trace.Add(trace.Record{Kind: trace.KindHandoff, Turn: a.turn, Task: t.task, Outcome: "stuck at " + r.StuckAt + ": " + r.Why,
			Handoff: &trace.Handoff{Where: "lib:" + p.Name + "/" + r.StuckAt, Reason: "low_conf", Mode: "write"}})
		a.emit("handoff", p.Name+": "+r.Why, 0)
		if r.Changed {
			// a walk that wrote and then stopped: the LLM starts from the
			// project as it was
			if err := a.W.Restore(ctx, t.snap); err != nil {
				return "", err
			}
		}
	}
	reply, err := a.loop(ctx, t)
	if err != nil {
		return "", err
	}
	if a.Learn && t.outcome == "replied" {
		if err := a.learn(ctx, t, reply, l); err != nil {
			a.emit("note", "learning: "+err.Error(), 0)
		}
	}
	return reply, nil
}

// learning is what the turn says about the library.
type learning struct {
	miss  bool           // no procedure served this kind of request
	near  *lib.Procedure // recall's best match, rejected by its own gate
	stuck *lib.Procedure // walked and stopped partway
	why   string         // where and why it stopped
}

func containsFold(xs []string, s string) bool {
	for _, x := range xs {
		if strings.EqualFold(strings.TrimSpace(x), strings.TrimSpace(s)) {
			return true
		}
	}
	return false
}
