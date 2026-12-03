package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/xen0bit/dbox/internal/agent"
	"github.com/xen0bit/dbox/internal/lib"
	"github.com/xen0bit/dbox/internal/llm"
)

// The full-screen chat: a transcript that streams the LLM's reasoning and
// reply, d1's route and decisions, every tool call with its output, checks
// and learning; an input box; a status line. Everything the agent does runs
// off the UI goroutine; its events reach the UI through one ordered queue.

// block kinds
const (
	bUser    = iota
	bAnswer  // an LLM call's stream (loop or check), or d1's reply
	bTool    // one tool call and its output
	bEvent   // one line about what happened (route, check, learn, ...)
	bInfo    // command output, plain
	bDiff    // a diff
	bError   // an error
	bFooter  // the end of a turn
	bVerbose // a line shown only in verbose mode (d1 decisions)
)

type block struct {
	kind  int
	text  string // user, event, info, diff, error, footer: the text; answer: the final reply
	style lipgloss.Style

	// answer
	src       string // llm, check, d1
	step      int
	raw       string // streamed content
	reasoning string // streamed reasoning (from the server's reasoning channel)
	callName  string // a tool call being written
	callArgs  string
	final     bool // the reply is complete (text holds it)
	streaming bool

	// tool
	tool, args, out string
	code            int
	running         bool

	cache  string
	cacheW int
	cacheV bool
	dirty  bool
}

type (
	logMsg     string
	startedMsg struct {
		s      *session
		a      *agent.Agent
		client *llm.Client
		err    error
	}
	eventMsg    agent.Event
	turnDoneMsg struct {
		err     error
		dur     time.Duration
		cancel  bool
		changes int
		procs   int
		used, w int
	}
	cmdDoneMsg struct {
		blocks  []block
		changes int
		procs   int
		used, w int
	}
)

type tui struct {
	ctx    context.Context
	o      *chatOpts
	prog   *tea.Program
	events chan tea.Msg // agent events and the end of work, in order
	logTo  string

	s      *session
	a      *agent.Agent
	client *llm.Client

	vp viewport.Model
	ta textarea.Model
	sp spinner.Model
	w  int
	h  int

	blocks   []*block
	cur      *block // the LLM call streaming now
	starting bool
	startLog string
	failed   bool

	busy      bool
	cancel    context.CancelFunc
	turnStart time.Time
	activity  string
	llmCalls  int
	learnLLM  int
	d1Calls   int
	toks      int

	confirm    bool
	confirmFor []string

	verbose bool
	mouse   bool

	hist  []string
	hpos  int
	draft string

	procs   int
	changes int
	used    int
	window  int
}

var slashCmds = []string{"/apply", "/clear", "/compact", "/context", "/diff", "/discard", "/exit", "/help", "/library", "/mouse", "/quit", "/reset", "/think", "/trust", "/verbose", "/why"}

const helpText = `keys
  enter            send            alt+enter / ctrl+j   new line
  esc / ctrl+c     stop the turn   ctrl+c (idle)        clear input, then quit
  pgup / pgdn      scroll          shift+↑ / shift+↓    scroll a line
  ctrl+o           verbose (all output, reasoning, d1's decisions)
  ↑ / ↓            input history   tab                  complete a /command
commands
  /diff            the changes waiting in the sandbox
  /apply [path…]   write them to the project folder (asks first)
  /discard [path…] drop them
  /library         procedures d1 has learned for this project, and their trust
  /why             what the last turn did, step by step
  /context         how full the LLM's context is; the session summary
  /compact         summarize the conversation now
  /trust [n]       results the LLM checks before d1 serves a procedure alone
  /think [effort]  the LLM's reasoning effort (low, medium, high; off)
  /reset           forget the conversation (the library stays)
  /clear           clear the screen
  /mouse           toggle mouse wheel scrolling (off: the terminal selects text)
  /exit`

func runTUI(ctx context.Context, o *chatOpts) error {
	logTo := filepath.Join(cacheDir(), "dbox-tui.log")
	if restore, err := redirectStderr(logTo); err == nil {
		defer restore()
	}
	m := newTUI(ctx, o, logTo)
	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithContext(ctx))
	m.prog = p
	go m.forward()
	go m.start()
	_, err := p.Run()
	m.shutdown()
	if errors.Is(err, tea.ErrProgramKilled) {
		err = nil
	}
	return err
}

func newTUI(ctx context.Context, o *chatOpts, logTo string) *tui {
	ta := textarea.New()
	ta.Placeholder = "Ask about or change the project…  (/help)"
	ta.Prompt = "❯ "
	ta.ShowLineNumbers = false
	ta.CharLimit = 0
	ta.SetHeight(1)
	ta.KeyMap.InsertNewline = key.NewBinding(key.WithKeys("alt+enter", "ctrl+j"))
	ta.FocusedStyle.CursorLine = lipgloss.NewStyle()
	ta.FocusedStyle.Prompt = stUser
	ta.Focus()
	sp := spinner.New(spinner.WithSpinner(spinner.MiniDot))
	sp.Style = stD1
	m := &tui{ctx: ctx, o: o, logTo: logTo, ta: ta, sp: sp, vp: viewport.New(80, 20), starting: true,
		events: make(chan tea.Msg, 1<<14)}
	m.add(&block{kind: bInfo, text: stBold.Render("dbox") + stFaint.Render("  d1 + LLM, sandboxed  ·  "+o.mount)})
	return m
}

// forward hands agent events to the UI in order. The agent never waits on
// the UI: events queue here.
func (m *tui) forward() {
	for e := range m.events {
		m.prog.Send(e)
	}
}

func (m *tui) start() {
	s, url, err := startSession(m.ctx, m.o.mount, m.o.llmURL, m.o.llmModel, m.o.llmCtx, func(f string, a ...any) {
		m.prog.Send(logMsg(fmt.Sprintf(f, a...)))
	})
	if err != nil {
		m.prog.Send(startedMsg{err: err})
		return
	}
	a, client, err := newAgent(m.ctx, m.o, s, url, func(e agent.Event) {
		if e.Kind == "delta" {
			select {
			case m.events <- eventMsg(e):
			default: // a full queue drops a piece of stream, never blocks the agent
			}
			return
		}
		m.events <- eventMsg(e)
	})
	if err != nil {
		s.Close()
		m.prog.Send(startedMsg{err: err})
		return
	}
	m.prog.Send(startedMsg{s: s, a: a, client: client})
}

func (m *tui) shutdown() {
	if m.cancel != nil {
		m.cancel()
	}
	if m.s != nil {
		m.s.Close()
	}
}

func (m *tui) Init() tea.Cmd { return tea.Batch(textarea.Blink, m.sp.Tick) }

func (m *tui) add(b *block) *block {
	b.dirty = true
	m.blocks = append(m.blocks, b)
	return b
}

// current is the newest block of kind k from src in this turn, if it is
// the last answer block.
func (m *tui) lastTool(src, tool string) *block {
	for i := len(m.blocks) - 1; i >= 0; i-- {
		b := m.blocks[i]
		if b.kind == bUser {
			return nil
		}
		if b.kind == bTool && b.running && b.src == src && b.tool == tool {
			return b
		}
	}
	return nil
}

func (m *tui) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
		for _, b := range m.blocks {
			b.dirty = true
		}
		m.layout()
	case spinner.TickMsg:
		var c tea.Cmd
		m.sp, c = m.sp.Update(msg)
		cmds = append(cmds, c)
		if m.busy || m.starting {
			for _, b := range m.blocks {
				if b.running || b.streaming {
					b.dirty = true
				}
			}
			m.refresh()
		}
	case logMsg:
		m.startLog = string(msg)
		m.add(&block{kind: bEvent, text: "  " + string(msg), style: stFaint})
		m.refresh()
	case startedMsg:
		m.starting = false
		if msg.err != nil {
			m.failed = true
			m.add(&block{kind: bError, text: "could not start: " + msg.err.Error() + "\n(log: " + m.logTo + ")"})
		} else {
			m.s, m.a, m.client = msg.s, msg.a, msg.client
			procs, _ := lib.Load(m.o.library)
			m.procs = len(procs)
			m.add(&block{kind: bInfo, text: fmt.Sprintf("ready · %d procedures in the library · trust %d · trace %s", m.procs, m.o.trust, m.s.Tr.Path())})
		}
		m.refresh()
	case eventMsg:
		m.event(agent.Event(msg))
		m.refresh()
	case turnDoneMsg:
		m.busy, m.cancel, m.activity = false, nil, ""
		m.changes, m.procs, m.used, m.window = msg.changes, msg.procs, msg.used, msg.w
		for _, b := range m.blocks {
			if b.running || b.streaming {
				b.running, b.streaming, b.dirty = false, false, true
			}
		}
		switch {
		case msg.cancel:
			m.add(&block{kind: bError, text: "stopped. Any edits it made are still in the sandbox: /diff, /discard"})
		case msg.err != nil:
			m.add(&block{kind: bError, text: "error: " + msg.err.Error()})
		}
		m.add(&block{kind: bFooter, text: m.footer(msg.dur)})
		m.refresh()
	case cmdDoneMsg:
		m.busy, m.activity = false, ""
		for i := range msg.blocks {
			m.add(&msg.blocks[i])
		}
		if msg.changes >= 0 {
			m.changes = msg.changes
		}
		if msg.procs >= 0 {
			m.procs = msg.procs
		}
		if msg.w > 0 {
			m.used, m.window = msg.used, msg.w
		}
		m.refresh()
	case tea.MouseMsg:
		var c tea.Cmd
		m.vp, c = m.vp.Update(msg)
		cmds = append(cmds, c)
	case tea.KeyMsg:
		if c, handled := m.key(msg); handled {
			return m, c
		}
		var c tea.Cmd
		m.ta, c = m.ta.Update(msg)
		cmds = append(cmds, c)
		m.layout()
	}
	return m, tea.Batch(cmds...)
}

func (m *tui) key(k tea.KeyMsg) (tea.Cmd, bool) {
	if m.confirm {
		m.confirm = false
		if s := strings.ToLower(k.String()); s == "y" {
			done, err := m.s.W.Apply(m.confirmFor...)
			txt := "applied: " + strings.Join(done, ", ")
			if err != nil {
				txt += "\nerror: " + err.Error()
			}
			m.add(&block{kind: bInfo, text: txt, style: stOK})
			m.changes = len(m.s.W.Changes())
		} else {
			m.add(&block{kind: bInfo, text: "not applied", style: stFaint})
		}
		m.refresh()
		return nil, true
	}
	switch k.String() {
	case "ctrl+c":
		switch {
		case m.busy && m.cancel != nil:
			m.cancel()
			m.activity = "stopping…"
		case m.ta.Value() != "":
			m.ta.Reset()
			m.layout()
		default:
			return tea.Quit, true
		}
		return nil, true
	case "esc":
		if m.busy && m.cancel != nil {
			m.cancel()
			m.activity = "stopping…"
		}
		return nil, true
	case "ctrl+o":
		m.verbose = !m.verbose
		for _, b := range m.blocks {
			b.dirty = true
		}
		m.refresh()
		return nil, true
	case "pgup":
		m.vp.HalfPageUp()
		return nil, true
	case "pgdown":
		m.vp.HalfPageDown()
		return nil, true
	case "shift+up":
		m.vp.ScrollUp(1)
		return nil, true
	case "shift+down":
		m.vp.ScrollDown(1)
		return nil, true
	case "ctrl+home":
		m.vp.GotoTop()
		return nil, true
	case "ctrl+end":
		m.vp.GotoBottom()
		return nil, true
	case "tab":
		v := m.ta.Value()
		if strings.HasPrefix(v, "/") && !strings.Contains(v, " ") {
			var hits []string
			for _, c := range slashCmds {
				if strings.HasPrefix(c, v) {
					hits = append(hits, c)
				}
			}
			if len(hits) == 1 {
				m.ta.SetValue(hits[0] + " ")
			} else if len(hits) > 1 {
				m.add(&block{kind: bInfo, text: strings.Join(hits, "  "), style: stFaint})
				m.refresh()
			}
		}
		return nil, true
	case "up", "down":
		if strings.Contains(m.ta.Value(), "\n") || len(m.hist) == 0 {
			return nil, false
		}
		if m.hpos == len(m.hist) {
			m.draft = m.ta.Value()
		}
		if k.String() == "up" && m.hpos > 0 {
			m.hpos--
		} else if k.String() == "down" && m.hpos < len(m.hist) {
			m.hpos++
		}
		if m.hpos == len(m.hist) {
			m.ta.SetValue(m.draft)
		} else {
			m.ta.SetValue(m.hist[m.hpos])
		}
		m.layout()
		return nil, true
	case "enter":
		line := strings.TrimSpace(m.ta.Value())
		if line == "" {
			return nil, true
		}
		if strings.HasPrefix(line, "/") {
			cmd, keep := m.slash(line)
			if !keep {
				m.ta.Reset()
				m.remember(line)
			}
			m.layout()
			m.refresh()
			return cmd, true
		}
		if m.starting || m.failed || m.busy {
			return nil, true // keep the text; send it when ready
		}
		m.ta.Reset()
		m.remember(line)
		m.layout()
		return m.turn(line), true
	}
	return nil, false
}

func (m *tui) remember(line string) {
	if len(m.hist) == 0 || m.hist[len(m.hist)-1] != line {
		m.hist = append(m.hist, line)
	}
	m.hpos = len(m.hist)
	m.draft = ""
}

// turn runs one request off the UI goroutine.
func (m *tui) turn(line string) tea.Cmd {
	m.add(&block{kind: bUser, text: line})
	m.busy, m.turnStart, m.activity = true, time.Now(), "d1 is looking for a procedure"
	m.cur = nil
	m.llmCalls, m.learnLLM, m.d1Calls, m.toks = 0, 0, 0, 0
	ctx, cancel := context.WithCancel(m.ctx)
	m.cancel = cancel
	m.vp.GotoBottom()
	m.refresh()
	a, s, library := m.a, m.s, m.o.library
	return func() tea.Msg {
		start := time.Now()
		_, err := a.Turn(ctx, line)
		cancelled := ctx.Err() != nil
		cancel()
		d := turnDoneMsg{err: err, dur: time.Since(start), cancel: cancelled, changes: len(s.W.Changes())}
		procs, _ := lib.Load(library)
		d.procs = len(procs)
		uctx, ucancel := context.WithTimeout(m.ctx, 3*time.Second)
		d.used, d.w = a.Usage(uctx)
		ucancel()
		m.events <- d // after the turn's last event
		return nil
	}
}

func (m *tui) footer(dur time.Duration) string {
	who := "d1 served it"
	switch {
	case m.llmCalls > 0 && m.d1Calls > 0:
		who = "d1 + LLM"
	case m.llmCalls > 0:
		who = "LLM"
	}
	learn := ""
	if m.learnLLM > 0 {
		learn = fmt.Sprintf(" + %d learning", m.learnLLM)
	}
	return fmt.Sprintf("%s · %d LLM calls%s · %.1fs", who, m.llmCalls, learn, dur.Seconds())
}

// event turns one agent event into transcript blocks.
func (m *tui) event(e agent.Event) {
	switch e.Kind {
	case "route":
		m.add(&block{kind: bEvent, text: fmt.Sprintf("◆ d1 → %s (%.2f)", e.Detail, e.Prob), style: stD1})
		m.activity = "d1 is walking " + strings.TrimPrefix(e.Detail, "procedure ")
	case "d1":
		m.d1Calls++
		m.add(&block{kind: bVerbose, text: fmt.Sprintf("    d1 %s (%.2f)", e.Detail, e.Prob), style: stD1})
	case "llm":
		m.llmCalls++
		label := "the LLM is thinking"
		if e.Src == "check" {
			label = "the LLM is checking d1's result"
		}
		m.activity = fmt.Sprintf("%s (step %d)", label, e.Step)
		m.cur = m.add(&block{kind: bAnswer, src: e.Src, step: e.Step, streaming: true})
	case "delta":
		b := m.cur
		if b == nil {
			return
		}
		m.toks++
		switch e.Src {
		case "reasoning":
			b.reasoning += e.Detail
		case "content":
			b.raw += e.Detail
		case "call":
			if e.Tool != "" {
				b.callName = e.Tool
			}
			b.callArgs += e.Detail
			return // redrawn on the spinner tick: parsing long arguments per token is too slow
		}
		b.dirty = true
	case "llm_done":
		if b := m.cur; b != nil {
			b.streaming, b.dirty = false, true
			b.text = e.Detail // shown in the block's header
		}
	case "tool":
		if e.Src == "d1" {
			m.d1Calls++
		}
		m.add(&block{kind: bTool, src: e.Src, tool: e.Tool, args: e.Detail, running: true})
		switch e.Tool {
		case "run":
			m.activity = "running " + firstN(e.Detail, 60)
		case "read":
			m.activity = "reading " + e.Detail
		case "write":
			m.activity = "editing " + e.Detail
		}
	case "out":
		if b := m.lastTool(e.Src, e.Tool); b != nil {
			b.out, b.code, b.running, b.dirty = e.Detail, e.Code, false, true
		}
	case "check":
		st, mark := stCheck, "?"
		if e.Prob == 1 {
			st, mark = stOK, "✓"
		} else if strings.Contains(e.Detail, "wrong") {
			st, mark = stBad, "✗"
		}
		m.add(&block{kind: bEvent, text: mark + " check: " + e.Detail, style: st})
	case "handoff":
		m.add(&block{kind: bEvent, text: "↪ handing over to the LLM: " + e.Detail, style: stCheck})
	case "learning":
		if strings.HasPrefix(e.Detail, "writing") {
			m.learnLLM++
		}
		m.activity = "learning: " + e.Detail
		m.add(&block{kind: bEvent, text: "… " + e.Detail, style: stFaint})
	case "learn":
		m.add(&block{kind: bEvent, text: "+ " + e.Detail + " — d1 can serve requests like this now", style: stOK})
	case "compact":
		m.add(&block{kind: bEvent, text: "⇣ compacted: " + e.Detail, style: stD1})
	case "reply":
		if b := m.cur; b != nil && b.src == "llm" && !b.final {
			b.final, b.text, b.streaming, b.dirty = true, e.Detail, false, true
		} else {
			m.add(&block{kind: bAnswer, src: "d1", final: true, text: e.Detail})
		}
		if m.o.noLearn {
			m.activity = "finishing"
		} else {
			m.activity = "finishing (learning may follow)"
		}
	case "done":
	case "note":
		m.add(&block{kind: bEvent, text: "· " + e.Detail, style: stFaint})
	default:
		m.add(&block{kind: bEvent, text: e.Kind + " " + e.Detail, style: stFaint})
	}
}

// slash runs a /command. keep: leave the input as it is.
func (m *tui) slash(line string) (tea.Cmd, bool) {
	f := strings.Fields(line)
	name, args := f[0], f[1:]
	switch name {
	case "/exit", "/quit":
		return tea.Quit, false
	case "/help":
		m.add(&block{kind: bInfo, text: helpText})
		return nil, false
	case "/clear":
		m.blocks = nil
		return nil, false
	case "/verbose":
		m.verbose = !m.verbose
		for _, b := range m.blocks {
			b.dirty = true
		}
		return nil, false
	case "/mouse":
		m.mouse = !m.mouse
		if m.mouse {
			m.add(&block{kind: bInfo, text: "mouse wheel scrolls (the terminal no longer selects text; /mouse to undo)", style: stFaint})
			return tea.EnableMouseCellMotion, false
		}
		m.add(&block{kind: bInfo, text: "mouse off", style: stFaint})
		return tea.DisableMouse, false
	}
	if m.starting || m.failed {
		m.add(&block{kind: bError, text: "not ready yet"})
		return nil, true
	}
	if m.busy {
		m.add(&block{kind: bError, text: "busy: wait for the turn to finish, or esc to stop it"})
		return nil, true
	}
	switch name {
	case "/diff":
		d := m.s.W.Diff()
		if d == "" {
			m.add(&block{kind: bInfo, text: "(no changes)", style: stFaint})
		} else {
			m.add(&block{kind: bDiff, text: d})
		}
	case "/apply":
		if len(m.s.W.Changes()) == 0 {
			m.add(&block{kind: bInfo, text: "(no changes)", style: stFaint})
			break
		}
		m.add(&block{kind: bDiff, text: m.s.W.Diff()})
		m.confirm, m.confirmFor = true, args
		m.vp.GotoBottom()
	case "/discard":
		return m.async("discarding", func() cmdDoneMsg {
			if err := m.s.W.Discard(m.ctx, args...); err != nil {
				return cmdDoneMsg{blocks: []block{{kind: bError, text: "error: " + err.Error()}}, changes: -1, procs: -1}
			}
			return cmdDoneMsg{blocks: []block{{kind: bInfo, text: "discarded", style: stFaint}}, changes: len(m.s.W.Changes()), procs: -1}
		}), false
	case "/library":
		m.add(&block{kind: bInfo, text: strings.TrimRight(libraryText(m.o.library, m.a.Trust), "\n")})
	case "/why":
		m.add(&block{kind: bInfo, text: strings.TrimRight(whyText(m.s), "\n")})
	case "/reset":
		m.a.Reset()
		m.add(&block{kind: bInfo, text: "conversation forgotten (the library stays)", style: stFaint})
	case "/trust":
		if len(args) == 1 {
			n, err := strconv.Atoi(args[0])
			if err != nil || n < 0 {
				m.add(&block{kind: bError, text: "usage: /trust N (0: d1 serves without checks)"})
				break
			}
			m.a.Trust, m.o.trust = n, n
		}
		m.add(&block{kind: bInfo, text: fmt.Sprintf("trust %d: a procedure's results are checked by the LLM until %d in a row were right; then every %d-th", m.a.Trust, m.a.Trust, m.a.Spot), style: stFaint})
	case "/think":
		if len(args) == 1 {
			if args[0] == "off" {
				m.client.Think = ""
			} else {
				m.client.Think = args[0]
			}
		}
		t := m.client.Think
		if t == "" {
			t = "off"
		}
		m.add(&block{kind: bInfo, text: "LLM reasoning: " + t, style: stFaint})
	case "/context":
		return m.async("measuring the context", func() cmdDoneMsg {
			used, w := m.a.Usage(m.ctx)
			txt := fmt.Sprintf("context: ~%d of %d tokens (%.0f%%)", used, w, 100*float64(used)/float64(max(w, 1)))
			if sm := m.a.Summary(); sm != "" {
				txt += "\nsummary of the earlier session:\n" + sm
			}
			return cmdDoneMsg{blocks: []block{{kind: bInfo, text: txt}}, changes: -1, procs: -1, used: used, w: w}
		}), false
	case "/compact":
		return m.async("compacting", func() cmdDoneMsg {
			if err := m.a.Compact(m.ctx); err != nil {
				return cmdDoneMsg{blocks: []block{{kind: bError, text: "error: " + err.Error()}}, changes: -1, procs: -1}
			}
			used, w := m.a.Usage(m.ctx)
			return cmdDoneMsg{blocks: []block{{kind: bInfo, text: fmt.Sprintf("compacted: ~%d of %d tokens", used, w)}}, changes: -1, procs: -1, used: used, w: w}
		}), false
	default:
		m.add(&block{kind: bError, text: "unknown command " + name + " (/help)"})
		return nil, true
	}
	return nil, false
}

func (m *tui) async(what string, fn func() cmdDoneMsg) tea.Cmd {
	m.busy, m.activity, m.turnStart = true, what, time.Now()
	return func() tea.Msg {
		m.events <- fn()
		return nil
	}
}

// layout sizes the transcript, the input and the status line.
func (m *tui) layout() {
	if m.w == 0 {
		return
	}
	lines := m.ta.LineCount()
	lines = min(max(lines, 1), 8)
	m.ta.SetWidth(m.w)
	m.ta.SetHeight(lines)
	vh := m.h - lines - 2 // rule above the input, status line below
	m.vp.Width, m.vp.Height = m.w, max(vh, 3)
	m.refresh()
}

// refresh re-renders changed blocks and keeps the view at the bottom if it
// was there.
func (m *tui) refresh() {
	if m.w == 0 {
		return
	}
	atBottom := m.vp.AtBottom() || m.vp.TotalLineCount() <= m.vp.Height
	var parts []string
	for _, b := range m.blocks {
		if b.dirty || b.cacheW != m.w || b.cacheV != m.verbose {
			b.cache, b.cacheW, b.cacheV, b.dirty = m.render(b), m.w, m.verbose, false
		}
		if b.cache != "" {
			parts = append(parts, b.cache)
		}
	}
	m.vp.SetContent(strings.Join(parts, "\n"))
	if atBottom {
		m.vp.GotoBottom()
	}
}

func indent(s, pre string) string {
	ls := strings.Split(s, "\n")
	for i := range ls {
		ls[i] = pre + ls[i]
	}
	return strings.Join(ls, "\n")
}

func (m *tui) render(b *block) string {
	w := m.w - 4
	switch b.kind {
	case bUser:
		return "\n" + stUser.Render("❯ ") + lipgloss.NewStyle().Bold(true).Width(w).Render(b.text)
	case bInfo:
		return indent(b.style.Width(w).Render(b.text), "  ")
	case bEvent:
		return indent(b.style.Width(w).Render(b.text), "  ")
	case bVerbose:
		if !m.verbose {
			return ""
		}
		return indent(b.style.Width(w).Render(b.text), "  ")
	case bError:
		txt := b.text
		if !m.verbose {
			var more int
			txt, more = clipLines(txt, 4)
			txt = clipLine(txt, 4*w)
			if more > 0 || len(b.text) > len(txt) {
				txt += stFaint.Render(" (ctrl+o for all of it)")
			}
		}
		return indent(stBad.Width(w).Render(txt), "  ")
	case bDiff:
		return indent(renderDiff(b.text, w), "  ")
	case bFooter:
		return stFaint.Render("  ── " + b.text)
	case bTool:
		return m.renderTool(b, w)
	case bAnswer:
		return m.renderAnswer(b, w)
	}
	return b.text
}

func (m *tui) renderTool(b *block, w int) string {
	who := stLLM.Render("llm")
	switch b.src {
	case "d1":
		who = stD1.Render("d1 ")
	case "check":
		who = stCheck.Render("chk")
	}
	mark := "●"
	switch {
	case b.running:
		mark = m.sp.View()
	case b.code != 0:
		mark = stBad.Render("✗")
	default:
		mark = stOK.Render("●")
	}
	var head string
	switch b.tool {
	case "run":
		head = stCmd.Render("$ " + firstN(b.args, w*2))
	case "read":
		head = stFaint.Render("read ") + b.args
	case "write":
		head = stFaint.Render("edit ") + strings.TrimPrefix(b.args, "write ")
	default:
		head = b.tool + " " + b.args
	}
	out := "  " + mark + " " + who + " " + head
	if b.running || strings.TrimSpace(b.out) == "" {
		return out
	}
	limit := 6
	switch {
	case m.verbose:
		limit = 0
	case b.tool == "write":
		limit = 30
	case b.tool == "read":
		limit = 3
	}
	body, more := clipLines(b.out, limit)
	if b.tool == "write" && b.code == 0 {
		body = renderDiff(body, w)
	} else {
		var ls []string
		for _, l := range strings.Split(body, "\n") {
			ls = append(ls, clipLine(l, w))
		}
		body = stFaint.Render(strings.Join(ls, "\n"))
	}
	if b.code != 0 && b.tool == "run" {
		body += "\n" + stBad.Render(fmt.Sprintf("exit %d", b.code))
	}
	if more > 0 {
		body += "\n" + stFaint.Render(fmt.Sprintf("… %d more lines (ctrl+o)", more))
	}
	return out + "\n" + indent(body, "      ")
}

func (m *tui) renderAnswer(b *block, w int) string {
	var out []string
	label := stLLM.Render("llm")
	switch b.src {
	case "d1":
		label = stD1.Render("d1")
	case "check":
		label = stCheck.Render("check")
	}
	pv := previewBlocks(b.raw)
	reasoning := strings.TrimSpace(strings.TrimSpace(b.reasoning + "\n" + pv.reasoning))
	text := pv.text
	if b.final {
		t, r := splitThinking(b.text)
		text = strings.TrimSpace(t)
		if reasoning == "" {
			reasoning = r
		}
	}
	if reasoning != "" {
		switch {
		case m.verbose:
			out = append(out, indent(stThink.Width(w-2).Render(reasoning), "  │ "))
		case b.streaming && text == "" && b.callName == "":
			out = append(out, indent(stThink.Width(w-2).Render(lastLines(reasoning, 4)), "  │ "))
		default:
			out = append(out, stFaint.Render(fmt.Sprintf("  │ thought for %d lines (ctrl+o)", strings.Count(reasoning, "\n")+1)))
		}
	}
	if text != "" {
		if b.src == "check" && !m.verbose && !b.streaming {
			out = append(out, indent(stCheck.Width(w).Render(firstN(text, w*2)), "  "))
		} else {
			out = append(out, indent(renderMarkdown(text, w), "  "))
		}
	}
	if b.streaming && b.callName != "" {
		args := agent.PartialArgs(b.callArgs)
		switch {
		case b.callName == "write" && args["path"] != "" && args["new"] != "":
			body := args["new"]
			out = append(out, stFaint.Render(fmt.Sprintf("  → writing %s · %d lines so far", args["path"], strings.Count(body, "\n")+1)))
			var ls []string
			for _, l := range strings.Split(lastLines(body, 8), "\n") {
				ls = append(ls, clipLine(l, w-6))
			}
			out = append(out, indent(stFaint.Render(strings.Join(ls, "\n")), "      "))
		case b.callName == "run" && args["command"] != "":
			out = append(out, stFaint.Render("  → $ "+firstN(args["command"], w)))
		default:
			out = append(out, stFaint.Render("  → "+b.callName+" "+firstN(b.callArgs, w)))
		}
	}
	if b.streaming && pv.pendingCall {
		out = append(out, stFaint.Render("  → writing a tool call…"))
	}
	if b.streaming && text == "" && reasoning == "" && b.callName == "" {
		out = append(out, "  "+m.sp.View()+" "+stFaint.Render("waiting for the first token"))
	}
	if len(out) == 0 {
		return ""
	}
	head := "  " + label
	if b.src != "d1" {
		head += stFaint.Render(fmt.Sprintf(" step %d", b.step))
		if !b.streaming && !b.final && b.text != "" {
			head += stFaint.Render(" · " + b.text)
		}
	}
	if b.final || (b.src == "llm" && text != "" && !b.streaming) {
		head = "\n" + head
	}
	return head + "\n" + strings.Join(out, "\n")
}

func (m *tui) View() string {
	if m.w == 0 {
		return ""
	}
	rule := stRule.Render(strings.Repeat("─", m.w))
	return m.vp.View() + "\n" + rule + "\n" + m.ta.View() + "\n" + m.status()
}

func (m *tui) status() string {
	var left string
	switch {
	case m.confirm:
		n := len(m.confirmFor)
		what := fmt.Sprintf("%d changed files", m.changes)
		if n > 0 {
			what = strings.Join(m.confirmFor, ", ")
		}
		left = stStatusK.Render(" write "+what+" to "+m.s.W.HostDir()+"? ") + stStatus.Render("[y/N] ")
	case m.starting:
		left = stStatus.Render(" " + m.sp.View() + " starting the sandbox, d1 and the LLM… " + m.startLog + " ")
	case m.failed:
		left = stStatus.Render(" could not start (/exit) ")
	case m.busy:
		el := time.Since(m.turnStart).Seconds()
		extra := ""
		if m.toks > 0 {
			extra = fmt.Sprintf(" · %d tok", m.toks)
		}
		left = stStatus.Render(fmt.Sprintf(" %s %s · %.0fs%s · esc stops ", m.sp.View(), m.activity, el, extra))
	default:
		left = stStatus.Render(" ready ")
	}
	var right []string
	if m.changes > 0 {
		right = append(right, fmt.Sprintf("%d changed (/diff /apply)", m.changes))
	}
	right = append(right, fmt.Sprintf("lib %d", m.procs))
	if m.window > 0 {
		right = append(right, fmt.Sprintf("ctx %d%%", 100*m.used/m.window))
	}
	if m.o != nil {
		right = append(right, fmt.Sprintf("trust %d", m.o.trust))
	}
	if m.verbose {
		right = append(right, "verbose")
	}
	r := stStatus.Render(strings.Join(right, " · ") + " ")
	gap := m.w - lipgloss.Width(left) - lipgloss.Width(r)
	if gap < 0 {
		return lipgloss.NewStyle().MaxWidth(m.w).Render(left + r)
	}
	return left + stStatus.Render(strings.Repeat(" ", gap)) + r
}
