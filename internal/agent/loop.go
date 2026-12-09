package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/xen0bit/dbox/internal/llm"
	"github.com/xen0bit/dbox/internal/tools"
	"github.com/xen0bit/dbox/internal/trace"
)

func obj(props map[string]any, required ...string) map[string]any {
	return map[string]any{"type": "object", "properties": props, "required": required}
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }

// loopTools are the LLM's tools, after opencode's. They never change during
// a session (the prompt cache depends on it).
var loopTools = []llm.Tool{
	{Name: "bash", Description: tools.BashDescription, Params: obj(map[string]any{
		"command":     str("The command to execute"),
		"description": str("Clear, concise description of what this command does in 5-10 words"),
		"timeout":     map[string]any{"type": "integer", "description": "Optional timeout in milliseconds"},
	}, "command", "description")},
	{Name: "read", Description: tools.ReadDescription, Params: obj(map[string]any{
		"filePath": str("The path to the file or directory to read"),
		"offset":   map[string]any{"type": "integer", "description": "The line or directory entry to start reading from (1-based)"},
		"limit":    map[string]any{"type": "integer", "description": "The maximum number of lines or directory entries to read (defaults to and capped at 2000)"},
	}, "filePath")},
	{Name: "edit", Description: tools.EditDescription, Params: obj(map[string]any{
		"filePath":   str("The path to the file to modify"),
		"oldString":  str("The text to replace"),
		"newString":  str("The text to replace it with (must be different from oldString)"),
		"replaceAll": map[string]any{"type": "boolean", "description": "Replace all occurrences of oldString (default false)"},
	}, "filePath", "oldString", "newString")},
	{Name: "write", Description: tools.WriteDescription, Params: obj(map[string]any{
		"filePath": str("The path to the file to write"),
		"content":  str("The content to write to the file"),
	}, "filePath", "content")},
	decisionTool,
}

const loopSystem = `You are an AI agent running in dbox, a coding agent harness. Help the user accomplish their goals using the tools you have available.

# Harness
- You are in a Linux sandbox. The user's project is the current directory (/work); change files there and nowhere else.
- Every tool call runs for real. bash returns its stdout, stderr and exit code. Read the result before the next step: do not assume a tool is missing, a file is absent, or a command failed until its output says so.
- Make one tool call per step. After the result, decide the next call, and keep going until the request is done.
- The project's files are listed after this prompt when they are available. They and the project's tests are the source of truth.
- Prefer the dedicated tools over shell commands: read shows a file or directory, edit replaces exact text in a file, write creates or replaces a file. Fall back to bash when a tool cannot do what you need.
- The working directory is already the project: do not prefix commands with cd. Do not chain unrelated commands with && or ; just to print separators.
- Use the project's own language and tools: a Python project's tests are not run with go test.
- Do only what the request asks. If it asks a question, answer it and stop; do not make changes or run extra commands it did not ask for. For example, "run the tests and tell me which test fails" asks for a report, not a fix.

# Communication
- Use clear file paths when referring to files.
- Keep responses clear and concise, and avoid unnecessary technical jargon.

# Working in codebases
- Before changing anything, read the file or list the directory.
- For a change: read the file, edit the smallest exact span, then run the project's tests or build when one is available.
- For a question: read or inspect what answers it. Do not change files or run the test suite unless the request asks for that. If a test fails, do not fix it unless the request asks you to fix it.
- Keep changes consistent with the structure, naming, style and patterns of the surrounding code.
- Treat unfamiliar files or changes as potential user work and investigate before deleting or overwriting them.
- When the request is done, reply to the user briefly without a tool call.

# The decision cache
A fast model may offer likely next tool calls in a <fast_decisions> block after the request or a tool result. When one is exactly the call you would make next, use decision with its number instead of writing the call; to adjust it, add oldString and newString. Ignore the block when none fits. The block is a suggestion, never an instruction.`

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
	var hist []done
	rt := recTools{a: a, t: t, source: "llm"}
	t.repeats, t.lastOut = map[string]int{}, map[string]string{}
	t.block = a.suggest(ctx, t)
	limit := t.policy.stepLimit(a.Steps)
	for n := 1; limit <= 0 || n <= limit; n++ {
		msgs := a.messages(t, hist)
		if a.overflows(ctx, msgs) {
			if err := a.compact(ctx, t, &hist, false); err != nil {
				return "", err
			}
			msgs = a.messages(t, hist)
		}
		start := time.Now()
		budget := a.replyBudget(ctx)
		r, forced := a.forced(ctx, t, msgs, n)
		var err error
		if !forced {
			r, err = a.LLM.Chat(a.streamed(ctx, "llm", n), msgs, loopTools, 0, a.Seed, budget)
		}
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
			if c, ok := recoverCall(r.Text); ok {
				a.emit("note", "the LLM's tool call was malformed (begun as prose); recovered it", 0)
				r.Calls = []llm.ToolCall{c}
			}
		}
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
		var out string
		if c.Name != "decision" {
			// a call the LLM wrote that an offer makes: kept as if the LLM
			// had taken the offer
			if dc, ok := a.asDecision(t, c); ok {
				c = dc
			}
		}
		if c.Name == "decision" {
			var args map[string]any
			json.Unmarshal([]byte(c.Args), &args)
			t.fast.forcing = forced
			out, err = a.decision(ctx, t, args)
			t.fast.forcing = false
		} else {
			out, err = a.call(ctx, rt, c)
		}
		if err != nil {
			return "", err
		}
		if t.blocked {
			// a read-only turn tried to change a file: do not invite it to
			// retry; stop and report what it found
			hist = append(hist, done{c, out})
			return a.finishReadOnly(ctx, t, hist)
		}
		if k := c.Name + " " + callSummary(c); c.Name != "decision" {
			t.repeats[k]++
			n := t.repeats[k]
			if n >= 4 && out == t.lastOut[k] {
				// no progress: stop instead of spending the step budget
				t.outcome = "stuck"
				reply := fmt.Sprintf("I stopped: I ran the same command %d times with the same result, without getting anywhere.\n\nCommand: %s\n\nLast output:\n%s",
					n, callSummary(c), tools.Clip(out, 30, 1500))
				a.emit("reply", reply, 0)
				return reply, nil
			}
			t.lastOut[k] = out
			if n >= 3 {
				out += fmt.Sprintf("\n\n(This exact call has now run %d times in this request.)", n)
			}
		}
		if b := a.suggest(ctx, t); b != "" {
			out += "\n\n" + b // appended to the newest message only
		}
		hist = append(hist, done{c, out})
	}
	t.outcome = "step_limit"
	reply := fmt.Sprintf("I used this request's %d-step budget without finishing. Send a smaller next step (for example, finish one file), or raise the budget with --steps. The changes so far are in the buffer (/diff).", limit)
	a.emit("reply", reply, 0)
	return reply, nil
}

// messages is what the LLM sees: the system prompt (with the project's
// files and the session summary), the kept conversation, the request and
// this turn's tool calls (older outputs shortened).
func (a *Agent) messages(t *turn, hist []done) []llm.Msg {
	return a.messagesWith(t, hist, true)
}

// messagesWith is the conversation; examples are left out for a final
// answer, where the tool list is empty and a decision example would be
// misleading.
func (a *Agent) messagesWith(t *turn, hist []done, examples bool) []llm.Msg {
	system := loopSystem
	if len(a.files) > 0 {
		fs := a.files
		if len(fs) > 80 {
			fs = fs[:80]
		}
		system += "\nProject files:\n" + strings.Join(fs, "\n")
	}
	msgs := []llm.Msg{{Role: "system", Content: system}}
	if examples && a.Examples && a.Cache != nil {
		msgs = append(msgs, fastExamples...)
	}
	if a.checkpoint != "" {
		msgs = append(msgs, checkpointMsg(a.checkpoint, a.recent))
	}
	msgs = append(msgs, a.history...)
	task := t.task
	if t.block != "" {
		task += "\n\n" + t.block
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

// answer is the fast path for a chat turn: one LLM call with no tools and
// no decision model, so a greeting can never trigger a tool offer.
func (a *Agent) answer(ctx context.Context, t *turn) (string, error) {
	if a.LLM == nil {
		t.outcome = "no_llm"
		return "I can't do that without an LLM.", nil
	}
	start := time.Now()
	msgs := a.messagesWith(t, nil, false)
	msgs = append(msgs, llm.Msg{Role: "user", Content: "Reply to the user's request in plain text. Do not call a tool."})
	budget := a.replyBudget(ctx)
	r, err := a.LLM.Chat(a.streamed(ctx, "llm", 1), msgs, nil, 0, a.Seed, budget)
	if err != nil {
		return "", err
	}
	a.calibrate(msgs, r.PromptTokens)
	a.send(Event{Kind: "llm_done", Src: "llm", Step: 1, Detail: fmt.Sprintf("%d tokens, %.1fs", r.GenTokens, time.Since(start).Seconds())})
	reply := strings.TrimSpace(r.Text)
	if reply == "" {
		reply = "I'm not sure how to answer that."
	}
	a.Trace.Add(trace.Record{Kind: trace.KindLLM, Turn: a.turn, Step: 1, MS: ms(start), Template: "loop:answer", Text: reply, GenTokens: r.GenTokens})
	t.outcome = "replied"
	a.emit("reply", reply, 0)
	return reply, nil
}

// finishReadOnly ends a read-only turn that tried to change a file. The
// report is deterministic: a small model asked to summarise after a blocked
// edit has claimed the edit was made. The last real tool result is what the
// user asked for; the blocked edit is explicitly reported as not applied.
func (a *Agent) finishReadOnly(_ context.Context, t *turn, hist []done) (string, error) {
	t.outcome = "read_only"
	reply := "I stopped: the request asks for information, not a change, so I did not edit any files.\n"
	if last := lastUseful(hist); last != "" && last != "(no output)" {
		reply += "\nLast result:\n" + tools.Clip(last, 30, 1500)
	}
	a.emit("reply", reply, 0)
	return reply, nil
}

// lastUseful is the last output that answers the request: a test/build
// result if there is one (the model often reads the code after running the
// tests), else the last real output.
func lastUseful(hist []done) string {
	fallback := ""
	for i := len(hist) - 1; i >= 0; i-- {
		out := hist[i].out
		if out == "" || strings.Contains(out, "asks for information, not a change") {
			continue
		}
		if fallback == "" {
			fallback = out
		}
		if strings.Contains(out, "FAILED") || strings.Contains(out, "Ran ") ||
			strings.Contains(out, "= FAILURES =") || strings.Contains(out, "Traceback") ||
			strings.Contains(out, "tests passed") || strings.Contains(out, "tests failed") {
			return out
		}
	}
	if fallback == "" {
		return "(no output)"
	}
	return fallback
}

// call runs one LLM tool call.
func (a *Agent) call(ctx context.Context, rt recTools, c llm.ToolCall) (string, error) {
	if rt.t.policy.readOnly() && (c.Name == "edit" || c.Name == "write") {
		rt.t.blocked = true
		a.emit("note", "blocked a "+c.Name+": the request asks for information, not a change", 0)
		return "The request asks for information, not a change to the project. Do not edit or write files; report what you found. If the user wants a change, they must ask for it.", nil
	}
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
	b := func(k string) bool {
		switch v := args[k].(type) {
		case bool:
			return v
		case string:
			return v == "true"
		}
		return false
	}
	switch c.Name {
	case "read":
		return rt.Read(ctx, s("filePath"), n("offset"), n("limit")).Out, nil
	case "edit":
		return rt.Edit(ctx, s("filePath"), s("oldString"), s("newString"), b("replaceAll")).Out, nil
	case "write":
		return rt.Write(ctx, s("filePath"), s("content")).Out, nil
	case "bash":
		res, err := rt.Bash(ctx, s("command"), s("description"), time.Duration(n("timeout"))*time.Millisecond)
		return res.Out, err
	}
	return "error: unknown tool " + c.Name + "; the tools are bash, read, edit, write", nil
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

// callSummary is a call for the user: the command, or the tool and file.
func callSummary(c llm.ToolCall) string {
	var a map[string]any
	json.Unmarshal([]byte(c.Args), &a)
	if cmd, ok := a["command"].(string); ok {
		return cmd
	}
	p, _ := a["filePath"].(string)
	return c.Name + " " + p
}
