// Package agent runs dbox turns: the decision model (d1) first, through the
// project's library of procedures, and a capable LLM when d1 cannot do the
// request. After the LLM does a request, it may teach the library: it
// writes a procedure for that kind of request (or fixes the one that
// failed), checked by replaying it with d1 before it is kept.
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/xen0bit/dbox/internal/decide"
	"github.com/xen0bit/dbox/internal/llm"
	"github.com/xen0bit/dbox/internal/sandbox"
	"github.com/xen0bit/dbox/internal/tools"
	"github.com/xen0bit/dbox/internal/trace"
)

// Workspace is the sandbox as the agent needs it: the tools' workspace,
// plus the edit buffer's changes and snapshots (replay walks a procedure on
// the project as it was before the turn, then puts it back).
type Workspace interface {
	tools.Workspace
	Changes() []sandbox.Change
	Snapshot() sandbox.Snapshot
	ChangedSince(sandbox.Snapshot) []string
	Restore(context.Context, sandbox.Snapshot) error
}

// Chatter is an OpenAI-compatible chat endpoint (*llm.Client): tool calls
// for the loop, schema-constrained JSON for authoring.
type Chatter interface {
	Chat(ctx context.Context, msgs []llm.Msg, tools []llm.Tool, temperature float64, seed, maxTokens int) (llm.ChatReply, error)
	ChatJSON(ctx context.Context, msgs []llm.Msg, schema map[string]any, temperature float64, seed, maxTokens int) (llm.ChatReply, error)
}

// Config is what an agent is built from.
type Config struct {
	D      decide.Model
	LLM    Chatter // the fallback LLM; nil: d1 only
	Author Chatter // writes procedures; nil: LLM
	W      Workspace
	Trace  *trace.Writer

	Library string // the project's procedure library (a directory); "": no library, the LLM does everything
	Learn   bool   // let the LLM add and fix procedures
	Seeds   string // example procedures shown to the author for the format (templates/library)

	Context  int          // the LLM's context window in tokens; 0: ask the endpoint, else 16384
	Steps    int          // LLM loop step limit (default 12)
	Trust    int          // checked-right results before a procedure serves unchecked; 0: always unchecked
	Spot     int          // a trusted procedure's every Spot-th result is checked anyway; 0: never
	Seed     int          // LLM sampling seed
	Attempts int          // author attempts per procedure (default 3)
	Limits   tools.Limits // what tools show
	Events   func(Event)  // progress, for the UI
}

// Event is progress for the UI.
type Event struct {
	// route, d1 (a decision), llm (an LLM call starts), delta (a piece of
	// its reply), llm_done, tool (a tool call starts), out (its output),
	// check, handoff, learn, compact, reply (the answer, before learning),
	// done (the turn's outcome), note
	Kind   string
	Detail string
	Prob   float64
	Src    string // tool/llm: d1, llm, check (who acts); delta: content, reasoning or call
	Tool   string // tool/out: read, write, run; delta call: the tool's name, on its first piece
	Code   int    // out: exit code
	Step   int    // llm, llm_done: the step
}

// Agent runs turns for one session.
type Agent struct {
	Config
	tools   *tools.Tools
	turn    int
	history []llm.Msg // earlier requests and replies, for the LLM's context
	files   []string

	checkpoint  string  // summary of the older conversation (compaction); "" before any
	recent      string  // the turns kept beside it, as text
	ctxWindow   int     // the endpoint's context window, once asked
	charsPerTok float64 // calibrated from the server's token counts
}

// New builds an agent.
func New(c Config) *Agent {
	if c.Steps == 0 {
		c.Steps = 12
	}
	if c.Attempts == 0 {
		c.Attempts = 3
	}
	if c.Author == nil {
		c.Author = c.LLM
	}
	return &Agent{Config: c, tools: tools.New(c.W, c.Limits)}
}

// Reset forgets the conversation.
func (a *Agent) Reset() { a.history, a.checkpoint, a.recent = nil, "", "" }

// SetFiles gives the LLM the project's file list.
func (a *Agent) SetFiles(files []string) { a.files = files }

// Turn handles one request.
func (a *Agent) Turn(ctx context.Context, task string) (string, error) {
	a.turn++
	t := &turn{task: task, start: time.Now(), snap: a.W.Snapshot()}
	reply, err := a.run(ctx, t)
	rec := trace.Record{Kind: trace.KindTurn, Turn: a.turn, MS: ms(t.start), Task: task, Reply: reply, Steps: len(t.steps), Outcome: t.outcome}
	if err != nil {
		rec.Error, rec.Outcome = err.Error(), "error"
	}
	a.Trace.Add(rec)
	a.send(Event{Kind: "done", Detail: rec.Outcome})
	if err == nil {
		a.history = append(a.history, llm.Msg{Role: "user", Content: task}, llm.Msg{Role: "assistant", Content: reply})
	}
	return reply, err
}

// turn is one request's state.
type turn struct {
	task    string
	start   time.Time
	snap    sandbox.Snapshot // the project before the turn
	steps   []step           // tool calls made (by d1's walk or the LLM)
	llmRan  bool             // the LLM loop handled the request
	outcome string           // library, library-checked, replied, step_limit, ...
	hint    string           // for the LLM: why d1's result was rejected
}

// step is one tool call and what it showed.
type step struct {
	Src  string // d1 or llm
	Tool string
	Args string // as shown: the path, the command, the edit
	Out  string
	Code int
	// write: the edit itself, to record it
	Path, Old, New string
}

func (a *Agent) emit(kind, detail string, p float64) {
	a.send(Event{Kind: kind, Detail: detail, Prob: p})
}

func (a *Agent) send(e Event) {
	if a.Events != nil {
		a.Events(e)
	}
}

// streamed returns ctx with the LLM's reply streamed as delta events.
func (a *Agent) streamed(ctx context.Context, src string, step int) context.Context {
	a.send(Event{Kind: "llm", Src: src, Step: step})
	if a.Events == nil {
		return ctx
	}
	return llm.WithStream(ctx, func(d llm.Delta) {
		a.send(Event{Kind: "delta", Src: d.Kind, Tool: d.Name, Detail: d.Text, Step: step})
	})
}

func ms(t time.Time) float64 { return float64(time.Since(t).Microseconds()) / 1000 }

// recModel records every decision request as a trace record.
type recModel struct {
	a    *Agent
	role string
}

func (r *recModel) Ask(ctx context.Context, state any, qs map[string]any) (*decide.Answers, error) {
	t := time.Now()
	ans, err := r.a.D.Ask(ctx, state, qs)
	if err != nil {
		return nil, err
	}
	req, _ := json.Marshal(map[string]any{"state": state, "questions": qs})
	r.a.Trace.Add(trace.Record{Kind: trace.KindNode, Turn: r.a.turn, MS: ms(t), Node: r.role, Role: r.role, Request: req,
		Answers: ans.Raw, Tokens: ans.InputTokens})
	return ans, nil
}

func (a *Agent) d1(role string) *recModel { return &recModel{a: a, role: role} }

// ListFiles lists up to max project files (hidden ones left out), for the
// LLM's context.
func ListFiles(ctx context.Context, w tools.Workspace, max int) []string {
	r, err := w.Exec(ctx, fmt.Sprintf("find . -type f | grep -v '/\\.' | sed 's#^\\./##' | sort | head -%d", max), sandbox.ExecOptions{})
	if err != nil || r.ExitCode != 0 {
		return nil
	}
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(r.Stdout), "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}
