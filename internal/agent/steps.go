package agent

import (
	"context"

	"github.com/xen0bit/dbox/internal/tools"
	"github.com/xen0bit/dbox/internal/trace"
)

// recTools are the tools with each call recorded as a step of the turn:
// a d1 walk and the LLM loop both use them. (Replay, which only checks a
// procedure, uses the tools directly.)
type recTools struct {
	a      *Agent
	t      *turn
	source string // "d1" or "llm": who chose the call
}

func (r recTools) record(tool, args string, res tools.Result) {
	code := res.Code
	r.t.steps = append(r.t.steps, step{Src: r.source, Tool: tool, Args: args, Out: res.Out, Code: code})
	r.a.Trace.Add(trace.Record{Kind: trace.KindStep, Turn: r.a.turn, Step: len(r.t.steps), Action: tool, Text: args,
		Prov: []trace.Prov{{Source: r.source, Chars: len(args)}}, ExitCode: &code, Output: res.Out})
	r.a.send(Event{Kind: "out", Src: r.source, Tool: tool, Detail: res.Out, Code: code})
}

func (r recTools) starting(tool, args string) {
	r.a.send(Event{Kind: "tool", Src: r.source, Tool: tool, Detail: args})
}

func (r recTools) Read(ctx context.Context, path string, from, to int) tools.Result {
	r.starting("read", tools.RelPath(path))
	res := r.a.tools.Read(ctx, path, from, to)
	r.record("read", tools.RelPath(path), res)
	return res
}

func (r recTools) Write(ctx context.Context, path, old, nw string) tools.Result {
	r.starting("write", tools.RelPath(path))
	res := r.a.tools.Write(ctx, path, old, nw)
	r.record("write", "write "+tools.RelPath(path), res)
	s := &r.t.steps[len(r.t.steps)-1]
	s.Path, s.Old, s.New = tools.RelPath(path), old, nw
	return res
}

func (r recTools) Run(ctx context.Context, cmd string) (tools.Result, error) {
	r.starting("run", cmd)
	res, err := r.a.tools.Run(ctx, cmd)
	if err != nil {
		return res, err
	}
	r.record("run", cmd, res)
	return res, nil
}
