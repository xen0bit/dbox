// Package agent runs dbox turns: the LLM drives with four tools (bash,
// read, edit, write), and the decision model (d1) offers it next tool calls
// from the library of calls seen before, which it may take with decision.
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/xen0bit/dbox/internal/cache"
	"github.com/xen0bit/dbox/internal/decide"
	"github.com/xen0bit/dbox/internal/llm"
	"github.com/xen0bit/dbox/internal/sandbox"
	"github.com/xen0bit/dbox/internal/tools"
	"github.com/xen0bit/dbox/internal/trace"
)

// Workspace is the sandbox as the agent needs it: the tools' workspace,
// plus the edit buffer's changes and snapshots.
type Workspace interface {
	tools.Workspace
	Changes() []sandbox.Change
	Snapshot() sandbox.Snapshot
	ChangedSince(sandbox.Snapshot) []string
	Restore(context.Context, sandbox.Snapshot) error
}

// Chatter is an OpenAI-compatible chat endpoint (*llm.Client).
type Chatter interface {
	Chat(ctx context.Context, msgs []llm.Msg, tools []llm.Tool, temperature float64, seed, maxTokens int) (llm.ChatReply, error)
}

// Config is what an agent is built from.
type Config struct {
	D     decide.Model
	LLM   Chatter // nil: no LLM, nothing can be done
	W     Workspace
	Trace *trace.Writer

	Cache    *cache.DB     // the project's tool-call library; nil: no suggestions
	Learn    bool          // add this session's tool calls to the library
	Suggest  cache.Options // how many calls to consider and offer
	Deadline time.Duration // the most suggesting may hold up an LLM step (default 400ms)
	// Force: when d1 gives an offer at least this probability, the LLM's
	// step starts as a decision call, and the LLM only picks the number (0:
	// none fits, then it writes its own call). 0: never.
	Force float64
	// Examples: the conversation starts with a fixed example of offers
	// being taken (it never changes, so the prompt cache holds).
	Examples bool
	// Policy: let d1 classify a turn whose request has no clear verb or
	// question. Off: code alone (deterministic, for tests/evals).
	Policy bool

	Context int          // the LLM's context window in tokens; 0: ask the endpoint, else 16384
	Steps   int          // LLM loop step limit (default 12)
	Seed    int          // LLM sampling seed
	Limits  tools.Limits // what tools show
	Events  func(Event)  // progress, for the UI
}

// Event is progress for the UI.
type Event struct {
	// d1 (suggestions offered), llm (an LLM call starts), delta (a piece of
	// its reply), llm_done, tool (a tool call starts), out (its output),
	// learn, compact, reply (the answer), done (the turn's outcome), note
	Kind   string
	Detail string
	Prob   float64
	Src    string // tool/llm: d1 (a suggestion taken) or llm; delta: content, reasoning or call
	Tool   string // tool/out: bash, read, edit, write; delta call: the tool's name, on its first piece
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
	offers  int // suggestions numbered so far
	// a call's output when it last ran this session, and the calls that
	// gave the same output twice: running them again tells nothing new
	lastOut map[string]string
	same    map[string]bool
	force   struct {
		tried        bool
		prefix, stop string // how the LLM's template starts and ends a decision call
	}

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
	a := &Agent{Config: c, tools: tools.New(c.W, c.Limits)}
	if c.Examples {
		a.offers = exampleOffers // the session's numbers follow the example's
	}
	return a
}

// Reset forgets the conversation.
func (a *Agent) Reset() { a.history, a.checkpoint, a.recent = nil, "", "" }

// SetFiles gives the LLM the project's file list.
func (a *Agent) SetFiles(files []string) { a.files = files }

// Turn handles one request.
func (a *Agent) Turn(ctx context.Context, task string) (string, error) {
	a.turn++
	t := &turn{task: task, start: time.Now(), snap: a.W.Snapshot(), policy: a.policyFor(ctx, task)}
	var reply string
	var err error
	if t.policy == policyAnswer {
		reply, err = a.answer(ctx, t)
	} else {
		reply, err = a.loop(ctx, t)
	}
	// a turn that got nowhere, or ran out of budget, must not teach the
	// library its flailing calls (the reads/tests of a clean turn stay)
	if a.Cache != nil && a.Learn && (err != nil || t.outcome == "stuck" || t.outcome == "step_limit") {
		uctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		for _, l := range t.fast.learned {
			if uerr := a.Cache.Unlearn(uctx, l.template, l.args, l.prev); uerr != nil {
				a.cacheNote("unlearn", uerr)
				break
			}
		}
		cancel()
	}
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
	policy  policy // what the request asks for; sets the tools and the budget
	start   time.Time
	snap    sandbox.Snapshot  // the project before the turn
	blocked bool              // a read-only turn tried to change a file
	steps   []step            // tool calls made
	outcome string            // replied, step_limit, no_llm
	fast    fastState         // the cache's suggestions and what it learned
	repeats map[string]int    // the LLM's calls this turn, by name and arguments
	lastOut map[string]string // ... and the output each last gave
	block   string            // the suggestions offered with the request
}

// step is one tool call and what it showed.
type step struct {
	Src  string // d1 (a suggestion taken) or llm
	Tool string
	Args string // the call's arguments (JSON)
	Out  string
	Code int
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
