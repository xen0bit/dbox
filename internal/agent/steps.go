package agent

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/xen0bit/dbox/internal/tools"
	"github.com/xen0bit/dbox/internal/trace"
)

// recTools are the tools with each call recorded as a step of the turn and
// shown to the UI.
type recTools struct {
	a      *Agent
	t      *turn
	source string // "llm", or "d1" for a suggestion the LLM took
}

func argsJSON(m map[string]any) string {
	b, _ := json.Marshal(m)
	return string(b)
}

func (r recTools) record(tool, args string, res tools.Result) {
	code := res.Code
	r.t.steps = append(r.t.steps, step{Src: r.source, Tool: tool, Args: args, Out: res.Out, Code: code})
	r.a.Trace.Add(trace.Record{Kind: trace.KindStep, Turn: r.a.turn, Step: len(r.t.steps), Action: tool, Text: args,
		Prov: []trace.Prov{{Source: r.source, Chars: len(args)}}, ExitCode: &code, Output: res.Out})
	r.a.send(Event{Kind: "out", Src: r.source, Tool: tool, Detail: res.Out, Code: code})
	// a missing program fails even when a pipe hides it (`go test | head`
	// exits 0): such a call is neither learned nor offered again
	worked := code
	if worked == 0 && strings.Contains(res.Out, ": command not found") {
		worked = 127
	}
	r.a.track(r.t, tool, args, worked, res.Out)
	if worked == 0 {
		r.a.observe(r.t, tool, args, res.Out, r.source)
	}
}

func (r recTools) starting(tool, shown string) {
	r.a.send(Event{Kind: "tool", Src: r.source, Tool: tool, Detail: shown})
}

func (r recTools) Read(ctx context.Context, path string, offset, limit int) tools.Result {
	r.starting("read", tools.RelPath(path))
	res := r.a.tools.Read(ctx, path, offset, limit)
	m := map[string]any{"filePath": path}
	if offset > 0 {
		m["offset"] = offset
	}
	if limit > 0 {
		m["limit"] = limit
	}
	r.record("read", argsJSON(m), res)
	return res
}

func (r recTools) Edit(ctx context.Context, path, oldString, newString string, replaceAll bool) tools.Result {
	r.starting("edit", tools.RelPath(path))
	res := r.a.tools.Edit(ctx, path, oldString, newString, replaceAll)
	m := map[string]any{"filePath": path, "oldString": oldString, "newString": newString}
	if replaceAll {
		m["replaceAll"] = true
	}
	r.record("edit", argsJSON(m), res)
	return res
}

func (r recTools) Write(ctx context.Context, path, content string) tools.Result {
	r.starting("write", tools.RelPath(path))
	res := r.a.tools.Write(ctx, path, content)
	r.record("write", argsJSON(map[string]any{"filePath": path, "content": content}), res)
	return res
}

func (r recTools) Bash(ctx context.Context, cmd, description string, timeout time.Duration) (tools.Result, error) {
	r.starting("bash", cmd)
	res, err := r.a.tools.Bash(ctx, cmd, timeout)
	if err != nil {
		return res, err
	}
	m := map[string]any{"command": cmd, "description": description}
	if timeout > 0 {
		m["timeout"] = timeout.Milliseconds()
	}
	r.record("bash", argsJSON(m), res)
	return res, nil
}
