package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/xen0bit/dbox/internal/agent"
	"github.com/xen0bit/dbox/internal/decide"
	"github.com/xen0bit/dbox/internal/llm"
	"github.com/xen0bit/dbox/internal/sandbox"
	"github.com/xen0bit/dbox/internal/tmpl"
	"github.com/xen0bit/dbox/internal/trace"
)

// templatesDir finds templates/: $DBOX_TEMPLATES, ./templates, next to the binary.
func templatesDir() string {
	if d := os.Getenv("DBOX_TEMPLATES"); d != "" {
		return d
	}
	if st, err := os.Stat("templates/active.yaml"); err == nil && !st.IsDir() {
		return "templates"
	}
	if exe, err := os.Executable(); err == nil {
		for _, d := range []string{filepath.Join(filepath.Dir(exe), "templates"), filepath.Join(filepath.Dir(exe), "..", "templates")} {
			if _, err := os.Stat(filepath.Join(d, "active.yaml")); err == nil {
				return d
			}
		}
	}
	return "templates"
}

// stack is everything a session needs, started in parallel.
type stack struct {
	T  *tmpl.Set
	W  *sandbox.Workspace
	D  *decide.D1
	S  *llm.Server
	Tr *trace.Writer
}

func (s *stack) Close() {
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

type stackOpts struct {
	Dir      string
	NoLLM    bool
	TraceDir string
	Quiet    bool
}

func startStack(ctx context.Context, o stackOpts) (*stack, error) {
	t, err := tmpl.Load(templatesDir())
	if err != nil {
		return nil, err
	}
	s := &stack{T: t, D: &decide.D1{Opts: decide.Options()}}
	var wg sync.WaitGroup
	var werr, derr, lerr error
	logf := func(f string, a ...any) {
		if !o.Quiet {
			fmt.Fprintf(os.Stderr, f, a...)
		}
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		s.W, werr = openWorkspace(ctx, o.Dir)
		if werr == nil {
			logf("  sandbox ready in %v\n", s.W.Boot.Round(time.Millisecond))
		}
	}()
	go func() {
		defer wg.Done()
		md, err := s.D.Open(ctx)
		derr = err
		if err == nil {
			logf("  d1 ready on %s in %v\n", md.Info().Device, s.D.Load.Round(time.Millisecond))
		}
	}()
	if !o.NoLLM {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.S, lerr = llm.Start(ctx, llm.ServerConfig{LogPath: filepath.Join(cacheDir(), "llama-server.log")})
			if lerr == nil {
				logf("  lfm3 ready in %v\n", s.S.Load.Round(time.Millisecond))
			}
		}()
	}
	wg.Wait()
	for _, e := range []error{werr, derr, lerr} {
		if e != nil {
			s.Close()
			return nil, e
		}
	}
	dir := o.TraceDir
	if dir == "" {
		dir = filepath.Join(dataDir(), "traces")
	}
	if s.Tr, err = trace.Open(dir, trace.NewSession()); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func (s *stack) agent(flow string) (*agent.Agent, error) {
	var g llm.Generator
	if s.S != nil {
		g = s.S
	}
	return agent.New(s.T, flow, s.D, g, s.W, s.Tr)
}

func init() {
	register("chat", "interactive session: dbox [chat] [--no-llm] [DIR]", func(ctx context.Context, args []string) error {
		fs := flag.NewFlagSet("chat", flag.ExitOnError)
		mount := fs.String("mount", "", "folder to mount (or give it as the argument)")
		noLLM := fs.Bool("no-llm", false, "decision model only")
		flow := fs.String("flow", "", "flow name (default: active)")
		storeDir := fs.String("store", filepath.Join(dataDir(), "store"), "learned snippet store")
		noGrow := fs.Bool("no-grow", false, "do not learn new snippets")
		fs.Parse(args)
		if *mount == "" && fs.NArg() > 0 {
			*mount = fs.Arg(0)
		}
		if *mount == "" {
			*mount = "."
		}
		fmt.Fprintf(os.Stderr, "dbox: starting (mount %s)\n", *mount)
		s, err := startStack(ctx, stackOpts{Dir: *mount, NoLLM: *noLLM})
		if err != nil {
			return err
		}
		defer s.Close()
		a, err := s.agent(*flow)
		if err != nil {
			return err
		}
		a.ListFiles(ctx, 400)
		if a.Store, err = tmpl.OpenStore(*storeDir); err != nil {
			return err
		}
		a.GrowOn = !*noGrow
		fmt.Fprintf(os.Stderr, "  store: %d learned snippets in %s\n", a.Store.Count(), *storeDir)
		a.Events = func(e agent.Event) {
			p := ""
			if e.Prob > 0 {
				p = fmt.Sprintf(" (%.2f)", e.Prob)
			}
			switch e.Kind {
			case "reply":
				return
			case "exec":
				fmt.Fprintf(os.Stderr, "  \x1b[36m$ %s\x1b[0m%s\n", e.Detail, p)
			case "handoff":
				fmt.Fprintf(os.Stderr, "  \x1b[33m↪ llm %s\x1b[0m%s\n", e.Detail, p)
			case "grow":
				fmt.Fprintf(os.Stderr, "  \x1b[32m+ %s\x1b[0m%s\n", e.Detail, p)
			default:
				fmt.Fprintf(os.Stderr, "  \x1b[2m%s %s%s\x1b[0m\n", e.Kind, e.Detail, p)
			}
		}
		fmt.Fprintf(os.Stderr, "dbox: ready. trace: %s\n  /diff /apply [path] /discard /why /trace /node NAME@VER /reset /exit\n", s.Tr.Path())
		in := bufio.NewScanner(os.Stdin)
		in.Buffer(make([]byte, 1<<20), 1<<20)
		for fmt.Fprint(os.Stderr, "\n> "); in.Scan(); fmt.Fprint(os.Stderr, "\n> ") {
			line := strings.TrimSpace(in.Text())
			if line == "" {
				continue
			}
			if strings.HasPrefix(line, "/") {
				if done := slash(ctx, s, a, line); done {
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
	})
}

func slash(ctx context.Context, s *stack, a *agent.Agent, line string) bool {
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
	case "/node":
		for _, ref := range f[1:] {
			name, ver, _ := strings.Cut(ref, "@")
			if _, err := s.T.Node(ref); err != nil {
				if _, err2 := s.T.LLM(ref); err2 != nil {
					fmt.Println(err)
					continue
				}
			}
			a.Versions[name] = ver
			fmt.Printf("using %s@%s\n", name, ver)
		}
	case "/reload":
		t, err := tmpl.Load(templatesDir())
		if err != nil {
			fmt.Println(err)
			break
		}
		fl, err := t.Flow(a.Flow.Flow)
		if err != nil {
			fmt.Println(err)
			break
		}
		s.T, a.T, a.Flow = t, t, fl
		fmt.Println("templates reloaded")
	case "/why":
		for _, r := range s.Tr.Current() {
			switch r.Kind {
			case trace.KindNode:
				fmt.Printf("%-28s %-24s %4d tok %6.1fms  %s\n", r.Node, r.Role, r.Tokens, r.MS, summarize(r.Outcomes))
			case trace.KindLLM:
				fmt.Printf("%-28s %-24s %4d gen %6.1fms  %q\n", r.Template, "llm", r.GenTokens, r.MS, r.Text)
			case trace.KindHandoff:
				h := r.Handoff
				fmt.Printf("  handoff %s %s %s resolved=%v copied=%d %.2f->%.2f\n", h.Mode, h.Where, h.Reason, h.Resolved, h.CopiedFromLLM, h.BeforeProb, h.AfterProb)
			case trace.KindStep:
				fmt.Printf("  step %s [%s] %q prov=%s\n", r.Action, r.Snippet, r.Text, provString(r.Prov))
			}
		}
	case "/trace":
		enc := json.NewEncoder(os.Stdout)
		for _, r := range s.Tr.Current() {
			r.Prompt = ""
			enc.Encode(r)
		}
	default:
		fmt.Println("unknown command", f[0])
	}
	return false
}

func summarize(o any) string {
	b, _ := json.Marshal(o)
	var m map[string]tmpl.Outcome
	json.Unmarshal(b, &m)
	var parts []string
	for k, v := range m {
		val := fmt.Sprint(v.Value)
		if len(val) > 40 {
			val = val[:40] + "…"
		}
		if v.Type == "noul" {
			val = ""
		}
		parts = append(parts, fmt.Sprintf("%s=%s %s %.2f", k, v.Outcome, val, v.Prob))
	}
	sort.Strings(parts)
	return strings.Join(parts, "; ")
}

func provString(p []trace.Prov) string {
	var parts []string
	for _, x := range p {
		if x.Chars > 0 {
			parts = append(parts, fmt.Sprintf("%s:%d", x.Source, x.Chars))
		}
	}
	return strings.Join(parts, ",")
}
