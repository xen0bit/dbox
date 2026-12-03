package agent

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/xen0bit/dbox/internal/lib"
	"github.com/xen0bit/dbox/internal/llm"
	"github.com/xen0bit/dbox/internal/sandbox"
	"github.com/xen0bit/dbox/internal/tools"
	"github.com/xen0bit/dbox/internal/trace"
)

// A procedure serves unchecked only after its results were checked right
// Config.Trust times in a row. Until then (and on spot checks) the LLM
// checks each result against the project with read-only tools; a wrong
// result is undone, the LLM does the request, and the library learns from
// it. So a mistake learned once is found and repaired, not repeated.

const verifySystem = `A fast assistant handled the user's request below by following a procedure it learned earlier in this project. Check its result against the project. Use the tools to look at whatever shows whether it is right and complete: for an answer, the value it states; for a change, the change itself and every other place the request implies should change too. Do not change anything.
When you are sure, reply with exactly one line, without a tool call:
VERDICT: correct
or
VERDICT: wrong: <what is wrong, and what the right result is>`

// verifySteps bounds a check: it should look, not redo the work.
const verifySteps = 4

var verifyTools = []llm.Tool{loopTools[0], loopTools[2]} // read, run

type verdict struct {
	verdict string // correct, wrong, or "" (no verdict)
	reason  string
}

// verify has the LLM check a finished walk's result.
func (a *Agent) verify(ctx context.Context, t *turn, p *lib.Procedure, r lib.Result) (verdict, error) {
	if a.LLM == nil {
		return verdict{}, nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Request: %s\n\nWhat the assistant looked at:\n", t.task)
	for _, e := range r.Events {
		switch e.Kind {
		case "run", "read":
			fmt.Fprintf(&b, "- %s %s\n", e.Kind, firstLine(e.Value))
		case "choice", "span":
			fmt.Fprintf(&b, "- picked %s: %s\n", e.Node, tools.Clip(r.Values[e.Node], 3, 300))
		}
	}
	changed := a.W.ChangedSince(t.snap)
	if len(changed) > 0 {
		b.WriteString("\nThe change it made:\n")
		for _, c := range a.W.Changes() {
			for _, path := range changed {
				if c.Path == path {
					b.WriteString(tools.Clip(sandbox.UnifiedDiff(c.Path, string(c.Old), string(c.New), c.Old == nil, c.Deleted), 40, 2500))
				}
			}
		}
	}
	fmt.Fprintf(&b, "\nIts reply: %s\n", tools.Clip(r.Reply, 6, 600))
	msgs := []llm.Msg{{Role: "system", Content: verifySystem}, {Role: "user", Content: b.String()}}
	rt := recTools{a: a, t: t, source: "check"}
	for n := 1; n <= verifySteps; n++ {
		start := time.Now()
		rep, err := a.LLM.Chat(a.streamed(ctx, "check", n), msgs, verifyTools, 0, a.Seed, 1000)
		if err != nil {
			return verdict{}, err
		}
		text := rep.Text
		if len(rep.Calls) > 0 {
			text = rep.Calls[0].Name + " " + rep.Calls[0].Args
		}
		a.Trace.Add(trace.Record{Kind: trace.KindLLM, Turn: a.turn, Step: n, MS: ms(start), Template: "verify", Text: text, GenTokens: rep.GenTokens})
		a.send(Event{Kind: "llm_done", Src: "check", Step: n, Detail: fmt.Sprintf("%d tokens, %.1fs", rep.GenTokens, time.Since(start).Seconds())})
		if len(rep.Calls) == 0 {
			return parseVerdict(rep.Text), nil
		}
		c := rep.Calls[0]
		if c.ID == "" {
			c.ID = fmt.Sprintf("check_%d", n)
		}
		out := "error: this check can only read and run commands"
		if c.Name == "read" || c.Name == "run" {
			if out, err = a.call(ctx, rt, c); err != nil {
				return verdict{}, err
			}
		}
		msgs = append(msgs, llm.Msg{Role: "assistant", Calls: []llm.ToolCall{c}}, llm.Msg{Role: "tool", CallID: c.ID, Content: out})
	}
	return verdict{}, nil
}

func parseVerdict(text string) verdict {
	for _, l := range strings.Split(text, "\n") {
		l = strings.TrimSpace(strings.Trim(l, "*` "))
		i := strings.Index(strings.ToUpper(l), "VERDICT:")
		if i < 0 {
			continue
		}
		rest := strings.TrimSpace(l[i+len("VERDICT:"):])
		low := strings.ToLower(rest)
		switch {
		case strings.HasPrefix(low, "correct"):
			return verdict{verdict: "correct"}
		case strings.HasPrefix(low, "wrong"):
			reason := strings.TrimSpace(strings.TrimLeft(rest[len("wrong"):], ":—- "))
			if reason == "" {
				reason = "no reason given"
			}
			return verdict{verdict: "wrong", reason: reason}
		}
	}
	return verdict{}
}
