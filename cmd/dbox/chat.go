package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/x/term"

	"github.com/xen0bit/dbox/internal/agent"
	"github.com/xen0bit/dbox/internal/cache"
	"github.com/xen0bit/dbox/internal/decide"
	"github.com/xen0bit/dbox/internal/llm"
	"github.com/xen0bit/dbox/internal/sandbox"
	"github.com/xen0bit/dbox/internal/trace"
)

// projectLibrary is the project's library directory: per project (keyed
// by its absolute path), outside the project folder.
func projectLibrary(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256([]byte(abs))
	lib := filepath.Join(dataDir(), "projects", filepath.Base(abs)+"-"+hex.EncodeToString(h[:4]), "library")
	return lib, os.MkdirAll(lib, 0o755)
}

// session is everything a chat needs, started in parallel.
type session struct {
	W  *sandbox.Workspace
	D  *decide.D1
	S  *llm.Server // nil when the LLM is an endpoint
	Tr *trace.Writer
	C  *cache.DB // the project's tool-call library
}

func (s *session) Close() {
	if s.C != nil {
		s.C.Close()
	}
	if s.W != nil {
		s.W.Close()
	}
	if s.S != nil {
		s.S.Stop()
	}
	if s.Tr != nil {
		s.Tr.Close()
	}
}

// chatOpts are the chat command's settings.
type chatOpts struct {
	mount, llmURL, llmModel, think, library string
	llmCtx, window, steps                   int
	noLearn, plain, noExamples, noCache     bool
	noPolicy                                bool
	force                                   float64
	seed                                    int
}

func startSession(ctx context.Context, dir, llmURL, llmModel string, llmCtx int, logf func(string, ...any)) (*session, string, error) {
	s := &session{D: &decide.D1{Opts: decide.Options()}}
	var wg sync.WaitGroup
	var werr, derr, lerr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		if s.W, werr = openWorkspace(ctx, dir); werr == nil {
			logf("sandbox ready in %v", s.W.Boot.Round(time.Millisecond))
		}
	}()
	go func() {
		defer wg.Done()
		md, err := s.D.Open(ctx)
		if derr = err; err == nil {
			logf("d1 ready on %s in %v", md.Info().Device, s.D.Load.Round(time.Millisecond))
		}
	}()
	url := llmURL
	if url == "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if s.S, lerr = llm.Start(ctx, llm.ServerConfig{Model: llmModel, Ctx: llmCtx, LogPath: filepath.Join(cacheDir(), "llama-server.log")}); lerr == nil {
				logf("llm ready in %v", s.S.Load.Round(time.Millisecond))
			}
		}()
	} else {
		logf("llm at %s", url)
	}
	wg.Wait()
	for _, e := range []error{werr, derr, lerr} {
		if e != nil {
			s.Close()
			return nil, "", e
		}
	}
	if s.S != nil {
		url = s.S.URL
	}
	var err error
	if s.Tr, err = trace.Open(filepath.Join(dataDir(), "traces"), trace.NewSession()); err != nil {
		s.Close()
		return nil, "", err
	}
	return s, url, nil
}

// newAgent makes the session's agent; client is the loop's LLM client (its
// Think can be changed between turns).
func newAgent(ctx context.Context, o *chatOpts, s *session, url string, events func(agent.Event)) (*agent.Agent, *llm.Client, error) {
	if o.library == "" {
		var err error
		if o.library, err = projectLibrary(o.mount); err != nil {
			return nil, nil, err
		}
	}
	if err := os.MkdirAll(o.library, 0o755); err != nil {
		return nil, nil, err
	}
	if s.C == nil && !o.noCache {
		seed := ""
		if _, err := os.Stat(seedPath()); err == nil {
			seed = seedPath()
		}
		db, err := cache.Open(filepath.Join(o.library, "library.db"), seed)
		if err != nil {
			return nil, nil, err
		}
		s.C = db
	}
	client := &llm.Client{URL: url, HTTP: &http.Client{}, Think: o.think}
	cfg := agent.Config{D: s.D, LLM: client, W: s.W, Trace: s.Tr, Events: events,
		Cache: s.C, Learn: !o.noLearn && !o.noCache, Context: o.window, Steps: o.steps, Force: o.force, Examples: !o.noExamples && !o.noCache, Seed: o.seed, Policy: !o.noPolicy}
	a := agent.New(cfg)
	a.SetFiles(agent.ListFiles(ctx, s.W, 400))
	return a, client, nil
}

func init() {
	register("chat", "interactive session: dbox [chat] [flags] [DIR]", func(ctx context.Context, args []string) error {
		fs := flag.NewFlagSet("chat", flag.ExitOnError)
		var o chatOpts
		fs.StringVar(&o.mount, "mount", "", "folder to work in (or give it as the argument)")
		fs.StringVar(&o.llmURL, "llm-url", "", "the LLM: an OpenAI-compatible endpoint (default: start llama-server with --llm-model)")
		fs.StringVar(&o.llmModel, "llm-model", "", "GGUF to start llama-server with when no --llm-url")
		fs.StringVar(&o.think, "think", "", "reasoning effort for the LLM's loop (e.g. medium); empty: off")
		fs.StringVar(&o.library, "library", "", "the project's library directory (default: per project under the data dir)")
		fs.IntVar(&o.llmCtx, "ctx", 65536, "context window of the llama-server dbox starts when there is no --llm-url (65536: the most that keeps Bonsai 27B and d1 both on a 16 GB GPU); 0: the model's full trained context, partly on the CPU")
		fs.IntVar(&o.window, "context", 0, "the LLM's context window in tokens (default: what the endpoint reports)")
		fs.BoolVar(&o.noLearn, "no-learn", false, "use the library's suggestions but do not add this session's calls to it")
		fs.BoolVar(&o.noCache, "no-cache", false, "no tool-call cache and no offers (the LLM alone)")
		fs.BoolVar(&o.noPolicy, "no-policy", false, "classify the request with code only, never d1")
		fs.Float64Var(&o.force, "force", 0.8, "start the LLM's step as a decision call when d1 gives an offer at least this relevance (0: never)")
		fs.BoolVar(&o.noExamples, "no-examples", false, "leave out the fixed example of offers being taken at the start of the conversation")
		fs.IntVar(&o.seed, "seed", 0, "LLM sampling seed (0: the server's default)")
		fs.IntVar(&o.steps, "steps", 40, "LLM steps per request, at most; -1: no limit (the loop breaker still stops repeats)")
		fs.BoolVar(&o.plain, "plain", false, "line-by-line REPL instead of the full-screen UI (the default when stdin or stdout is not a terminal)")
		fs.Parse(args)
		if o.mount == "" && fs.NArg() > 0 {
			o.mount = fs.Arg(0)
		}
		if o.mount == "" {
			o.mount = "."
		}
		if o.llmCtx == 0 {
			o.llmCtx = -1
		}
		if !o.plain && term.IsTerminal(os.Stdin.Fd()) && term.IsTerminal(os.Stdout.Fd()) {
			return runTUI(ctx, &o)
		}
		return runPlain(ctx, &o)
	})
}

func runPlain(ctx context.Context, o *chatOpts) error {
	fmt.Fprintf(os.Stderr, "dbox: starting (mount %s)\n", o.mount)
	s, url, err := startSession(ctx, o.mount, o.llmURL, o.llmModel, o.llmCtx, func(f string, a ...any) { fmt.Fprintf(os.Stderr, "  "+f+"\n", a...) })
	if err != nil {
		return err
	}
	defer s.Close()
	events := func(e agent.Event) {
		p := ""
		if e.Prob > 0 {
			p = fmt.Sprintf(" (%.2f)", e.Prob)
		}
		switch e.Kind {
		case "delta", "llm", "llm_done", "reply", "done", "out":
		case "tool":
			if e.Tool == "bash" {
				fmt.Fprintf(os.Stderr, "  \x1b[36m%s $ %s\x1b[0m\n", e.Src, e.Detail)
			} else {
				fmt.Fprintf(os.Stderr, "  \x1b[2m%s %s %s\x1b[0m\n", e.Src, e.Tool, e.Detail)
			}
		case "handoff":
			fmt.Fprintf(os.Stderr, "  \x1b[33m↪ llm: %s\x1b[0m\n", e.Detail)
		case "learn":
			fmt.Fprintf(os.Stderr, "  \x1b[32m+ %s\x1b[0m\n", e.Detail)
		case "compact":
			fmt.Fprintf(os.Stderr, "  \x1b[35m⇣ compacted: %s\x1b[0m\n", e.Detail)
		default:
			fmt.Fprintf(os.Stderr, "  \x1b[2m%s %s%s\x1b[0m\n", e.Kind, e.Detail, p)
		}
	}
	a, _, err := newAgent(ctx, o, s, url, events)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "dbox: ready. %s  trace: %s\n  /diff /apply [path] /discard [path] /library /why /context /compact /reset /exit\n", libraryText(s.C), s.Tr.Path())
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<20)
	for fmt.Fprint(os.Stderr, "\n> "); in.Scan(); fmt.Fprint(os.Stderr, "\n> ") {
		line := strings.TrimSpace(in.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "/") {
			if done := slash(ctx, s, a, o.library, line); done {
				return nil
			}
			continue
		}
		t := time.Now()
		reply, err := a.Turn(ctx, line)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			continue
		}
		fmt.Printf("%s\n", reply)
		fmt.Fprintf(os.Stderr, "  \x1b[2m[%v]\x1b[0m\n", time.Since(t).Round(time.Millisecond))
	}
	return nil
}

func slash(ctx context.Context, s *session, a *agent.Agent, library, line string) bool {
	f := strings.Fields(line)
	switch f[0] {
	case "/exit", "/quit":
		return true
	case "/diff":
		d := s.W.Diff()
		if d == "" {
			d = "(no changes)\n"
		}
		fmt.Print(d)
	case "/apply":
		if len(s.W.Changes()) == 0 {
			fmt.Println("(no changes)")
			break
		}
		fmt.Print(s.W.Diff())
		fmt.Fprintf(os.Stderr, "write these changes to %s? [y/N] ", s.W.HostDir())
		var yes string
		fmt.Scanln(&yes)
		if strings.ToLower(strings.TrimSpace(yes)) != "y" {
			fmt.Println("not applied")
			break
		}
		done, err := s.W.Apply(f[1:]...)
		fmt.Println("applied:", strings.Join(done, ", "))
		if err != nil {
			fmt.Println("error:", err)
		}
	case "/discard":
		if err := s.W.Discard(ctx, f[1:]...); err != nil {
			fmt.Println("error:", err)
		}
	case "/reset":
		a.Reset()
	case "/context":
		used, w := a.Usage(ctx)
		fmt.Printf("context: ~%d of %d tokens (%.0f%%)\n", used, w, 100*float64(used)/float64(w))
		if sm := a.Summary(); sm != "" {
			fmt.Printf("summary of the earlier session:\n%s\n", sm)
		}
	case "/compact":
		if err := a.Compact(ctx); err != nil {
			fmt.Println("error:", err)
			break
		}
		used, w := a.Usage(ctx)
		fmt.Printf("compacted: ~%d of %d tokens\n", used, w)
	case "/library":
		fmt.Print(libraryText(s.C))
	case "/why":
		fmt.Print(whyText(s))
	default:
		fmt.Println("unknown command", f[0])
	}
	return false
}

func firstN(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		s = s[:n] + "…"
	}
	return s
}

// libraryCount is how many call templates the project's library knows.
func libraryCount(c *cache.DB) int {
	if c == nil {
		return 0
	}
	own, _ := c.Count(context.Background())
	return own
}

// libraryText describes the library: its size and the project's most used
// templates, with how often d1's offers of them were taken.
func libraryText(c *cache.DB) string {
	if c == nil {
		return "(no library)\n"
	}
	ctx := context.Background()
	own, seed := c.Count(ctx)
	var b strings.Builder
	fmt.Fprintf(&b, "library: %d call templates from this project, %d in the seed\n", own, seed)
	rows, err := c.SQL().QueryContext(ctx, `SELECT tool, shape, seen, shown, taken, edited FROM template ORDER BY seen DESC, last_used DESC LIMIT 20`)
	if err != nil {
		return b.String() + "error: " + err.Error() + "\n"
	}
	defer rows.Close()
	for rows.Next() {
		var tool, shape string
		var seen, shown, taken, edited int
		if rows.Scan(&tool, &shape, &seen, &shown, &taken, &edited) == nil {
			fmt.Fprintf(&b, "  %4d× %-6s %-60s offered %d, taken %d, changed %d\n", seen, tool, firstN(shape, 60), shown, taken, edited)
		}
	}
	return b.String()
}

// whyText is what the last turn did: decisions, LLM calls, steps.
func whyText(s *session) string {
	var b strings.Builder
	for _, r := range s.Tr.Current() {
		switch r.Kind {
		case trace.KindNode:
			fmt.Fprintf(&b, "  d1   %-36s %6.1fms\n", r.Role, r.MS)
		case trace.KindLLM:
			fmt.Fprintf(&b, "  llm  %-36s %6.1fms  %s\n", r.Template, r.MS, firstN(r.Text, 100))
		case trace.KindStep:
			fmt.Fprintf(&b, "  step %s %s\n", r.Action, firstN(r.Text, 100))
		}
	}
	if b.Len() == 0 {
		return "(nothing yet)\n"
	}
	return b.String()
}
