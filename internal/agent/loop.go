package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/xen0bit/dbox/internal/llm"
	"github.com/xen0bit/dbox/internal/trace"
)

var loopTools = []llm.Tool{
	{Name: "read", Description: "Show a file with line numbers. Long files show the first lines; use from/to for others.",
		Params: map[string]any{"type": "object", "properties": map[string]any{
			"path": map[string]any{"type": "string"},
			"from": map[string]any{"type": "integer", "description": "first line (optional)"},
			"to":   map[string]any{"type": "integer", "description": "last line (optional)"},
		}, "required": []string{"path"}}},
	{Name: "write", Description: "Edit a file: replace old (exact text, appearing once) with new. With old empty, create the file with new as its content.",
		Params: map[string]any{"type": "object", "properties": map[string]any{
			"path": map[string]any{"type": "string"},
			"old":  map[string]any{"type": "string"},
			"new":  map[string]any{"type": "string"},
		}, "required": []string{"path", "old", "new"}}},
	{Name: "run", Description: "Run a shell command in the project directory and show its output.",
		Params: map[string]any{"type": "object", "properties": map[string]any{
			"command": map[string]any{"type": "string"},
		}, "required": []string{"command"}}},
}

const loopSystem = `You are a coding assistant in the user's project (current directory). Tools: read a file, write (edit) a file, run a shell command. Look before you change anything. When you have the answer, or the requested change is made, reply to the user briefly without a tool call.`

// keepFull is how many recent tool results the LLM sees in full; older
// ones shrink to a line, so long tasks stay within context.
const keepFull = 6

// done is one tool call the LLM made this turn and what it showed.
type done struct {
	call llm.ToolCall
	out  string
}

// replyBudget is the loop's reply budget per step (thinking adds to it):
// a quarter of the context window, so a step can write a file of a few
// hundred lines, at most 16k tokens. It is also reserved in the window.
func (a *Agent) replyBudget(ctx context.Context) int {
	return min(max(a.window(ctx)/4, 1000), 16384)
}

// loop has the LLM do the request with the three tools. Before each step
// the conversation is compacted if it would not fit the context window.
func (a *Agent) loop(ctx context.Context, t *turn) (string, error) {
	cutOffs := 0
	if a.LLM == nil {
		t.outcome = "no_llm"
		return "I can't do that without an LLM.", nil
	}
	t.llmRan = true
	var hist []done
	rt := recTools{a: a, t: t, source: "llm"}
	for n := 1; n <= a.Steps; n++ {
		msgs := a.messages(t, hist)
		if a.overflows(ctx, msgs) {
			if err := a.compact(ctx, t, &hist, false); err != nil {
				return "", err
			}
			msgs = a.messages(t, hist)
		}
		start := time.Now()
		budget := a.replyBudget(ctx)
		r, err := a.LLM.Chat(a.streamed(ctx, "llm", n), msgs, loopTools, 0, a.Seed, budget)
		if llm.IsContextError(err) {
			// the estimate or the window was off: learn the window, compact
			// everything that can be, retry once
			a.learnWindow(ctx, err, msgs, budget)
			if cerr := a.compact(ctx, t, &hist, true); cerr != nil {
				return "", cerr
			}
			msgs = a.messages(t, hist)
			budget = a.replyBudget(ctx)
			r, err = a.LLM.Chat(a.streamed(ctx, "llm", n), msgs, loopTools, 0, a.Seed, budget)
		}
		if llm.IsCutOffCall(err) && cutOffs < 2 {
			// a server that checks the reply itself rejects a cut-off call
			cutOffs++
			a.emit("note", "the LLM's tool call ran past the reply limit and was cut off; asking it to write in parts", 0)
			hist = append(hist, done{llm.ToolCall{ID: fmt.Sprintf("call_%d", n), Name: "write", Args: "{}"}, cutOffNote(budget, "")})
			continue
		}
		if err != nil {
			return "", err
		}
		a.calibrate(msgs, r.PromptTokens)
		text := r.Text
		if len(r.Calls) > 0 {
			text = r.Calls[0].Name + " " + r.Calls[0].Args
		}
		a.Trace.Add(trace.Record{Kind: trace.KindLLM, Turn: a.turn, Step: n, MS: ms(start), Template: "loop", Text: text, GenTokens: r.GenTokens})
		a.send(Event{Kind: "llm_done", Src: "llm", Step: n, Detail: fmt.Sprintf("%d tokens, %.1fs", r.GenTokens, time.Since(start).Seconds())})
		if len(r.Calls) == 0 {
			t.outcome = "replied"
			a.emit("reply", r.Text, 0)
			return r.Text, nil
		}
		c := r.Calls[0] // one call per step keeps the transcript simple
		if c.ID == "" {
			c.ID = fmt.Sprintf("call_%d", n)
		}
		if !json.Valid([]byte(c.Args)) {
			// cut off at the reply limit (or garbled): keep what can be
			// kept, and put only valid JSON back in the history, which the
			// server re-parses on every request
			out, args := a.salvage(ctx, rt, c, budget, r.Finish == "length")
			c.Args = args
			hist = append(hist, done{c, out})
			continue
		}
		out, err := a.call(ctx, rt, c)
		if err != nil {
			return "", err
		}
		hist = append(hist, done{c, out})
	}
	t.outcome = "step_limit"
	a.emit("reply", "I ran out of steps before finishing.", 0)
	return "I ran out of steps before finishing.", nil
}

// messages is what the LLM sees: the system prompt (with the project's
// files and the session summary), the kept conversation, the request and
// this turn's tool calls (older outputs shortened).
func (a *Agent) messages(t *turn, hist []done) []llm.Msg {
	system := loopSystem
	if len(a.files) > 0 {
		fs := a.files
		if len(fs) > 80 {
			fs = fs[:80]
		}
		system += "\nProject files:\n" + strings.Join(fs, "\n")
	}
	msgs := []llm.Msg{{Role: "system", Content: system}}
	if a.checkpoint != "" {
		msgs = append(msgs, checkpointMsg(a.checkpoint, a.recent))
	}
	msgs = append(msgs, a.history...)
	task := t.task
	if t.hint != "" {
		task += "\n\n(Note: " + t.hint + ")"
	}
	msgs = append(msgs, llm.Msg{Role: "user", Content: task})
	for i, h := range hist {
		out := h.out
		if i < len(hist)-keepFull {
			out = fmt.Sprintf("[earlier output, %d lines, left out] %s", strings.Count(out, "\n")+1, firstLine(out))
		}
		msgs = append(msgs, llm.Msg{Role: "assistant", Calls: []llm.ToolCall{h.call}}, llm.Msg{Role: "tool", CallID: h.call.ID, Content: out})
	}
	return msgs
}

// call runs one LLM tool call.
func (a *Agent) call(ctx context.Context, rt recTools, c llm.ToolCall) (string, error) {
	var args map[string]any
	if err := json.Unmarshal([]byte(c.Args), &args); err != nil {
		return "error: arguments are not valid JSON: " + err.Error(), nil
	}
	s := func(k string) string { v, _ := args[k].(string); return v }
	n := func(k string) int {
		switch v := args[k].(type) {
		case float64:
			return int(v)
		case string:
			i, _ := strconv.Atoi(v)
			return i
		}
		return 0
	}
	switch c.Name {
	case "read":
		return rt.Read(ctx, s("path"), n("from"), n("to")).Out, nil
	case "write":
		return rt.Write(ctx, s("path"), s("old"), s("new")).Out, nil
	case "run":
		res, err := rt.Run(ctx, s("command"))
		return res.Out, err
	}
	return "error: unknown tool " + c.Name + "; the tools are read, write, run", nil
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 160 {
		s = s[:160] + "…"
	}
	return s
}
