// Package tools is the one implementation of dbox's three tools — read,
// write, run — over the sandbox workspace. The LLM's loop, the decision
// model's procedure walks and the replay that admits procedures all use it,
// so a procedure behaves the same when it is checked and when it is used.
package tools

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/xen0bit/dbox/internal/sandbox"
)

// Workspace is what the tools need from the sandbox.
type Workspace interface {
	Exec(ctx context.Context, cmd string, o sandbox.ExecOptions) (sandbox.Result, error)
	ReadFile(rel string) ([]byte, error)
	WriteFile(ctx context.Context, rel string, data []byte) error
	Sync(ctx context.Context) ([]string, error)
}

// Result is one tool call's outcome. Out is what the caller (an LLM or a
// procedure) sees; Code is 0 on success.
type Result struct {
	Out   string
	Code  int
	Value string // for procedures: the whole content (a read's numbered lines, a command's stdout), unannotated
}

// OK reports success.
func (r Result) OK() bool { return r.Code == 0 }

// Limits bound what a tool shows.
type Limits struct {
	ReadLines int           // lines a read shows (default 150)
	OutLines  int           // lines a command's output shows, head and tail (default 120)
	OutChars  int           // characters, head and tail (default 12000)
	Timeout   time.Duration // per command (default 30s)
}

func (l Limits) withDefaults() Limits {
	if l.ReadLines == 0 {
		l.ReadLines = 150
	}
	if l.OutLines == 0 {
		l.OutLines = 120
	}
	if l.OutChars == 0 {
		l.OutChars = 12000
	}
	if l.Timeout == 0 {
		l.Timeout = 30 * time.Second
	}
	return l
}

// Tools runs the three tools on a workspace.
type Tools struct {
	W   Workspace
	Lim Limits
}

// New returns tools over w.
func New(w Workspace, lim Limits) *Tools { return &Tools{W: w, Lim: lim.withDefaults()} }

// Read shows a file with line numbers ("12<TAB>text"), from line from to
// line to (0: to the end), at most ReadLines lines, and says what is not
// shown.
func (t *Tools) Read(_ context.Context, path string, from, to int) Result {
	path = RelPath(path)
	b, err := t.W.ReadFile(path)
	if err != nil {
		return Result{Out: "error: cannot read " + path + " (no such file; list files with run, e.g. ls or rg --files)", Code: 1}
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	if len(b) == 0 {
		return Result{Out: "(" + path + " is empty)"}
	}
	total := len(lines)
	if from < 1 {
		from = 1
	}
	if to <= 0 || to > total {
		to = total
	}
	if from > total {
		return Result{Out: fmt.Sprintf("error: %s has %d lines", path, total), Code: 1}
	}
	var all strings.Builder
	for i := from; i <= to; i++ {
		fmt.Fprintf(&all, "%d\t%s\n", i, lines[i-1])
	}
	end := to
	if end-from+1 > t.Lim.ReadLines {
		end = from + t.Lim.ReadLines - 1
	}
	var o strings.Builder
	for i := from; i <= end; i++ {
		fmt.Fprintf(&o, "%d\t%s\n", i, lines[i-1])
	}
	if end < to || from > 1 || to < total {
		fmt.Fprintf(&o, "[shown lines %d-%d of %d; read with from/to for others, or search with run]\n", from, end, total)
	}
	return Result{Out: strings.TrimSuffix(o.String(), "\n"), Value: strings.TrimSuffix(all.String(), "\n")}
}

// Write replaces old with new in path (old must appear exactly once; line
// numbers copied from read output are removed). An empty old creates the
// file, or replaces a file only when the new text keeps most of it.
func (t *Tools) Write(ctx context.Context, path, old, nw string) Result {
	path = RelPath(path)
	old, nw = StripNumbers(old), StripNumbers(nw)
	before, rerr := t.W.ReadFile(path)
	var data string
	if old == "" {
		if rerr == nil && !KeepsMost(string(before), nw) {
			return Result{Out: "error: " + path + " exists and this would drop most of it. To change part of it, give old (the exact lines to replace, without line numbers) and new.", Code: 1}
		}
		data = nw
		if !strings.HasSuffix(data, "\n") {
			data += "\n"
		}
	} else {
		if rerr != nil {
			return Result{Out: "error: cannot read " + path, Code: 1}
		}
		cur := string(before)
		switch n := strings.Count(cur, old); {
		case n == 0:
			alt := matchLoose(cur, old) // tolerate trailing whitespace differences
			if alt == "" {
				return Result{Out: "error: old text not found in " + path + " (copy it exactly, with indentation; read the file again first)", Code: 1}
			}
			old = alt
		case n > 1:
			return Result{Out: fmt.Sprintf("error: old text appears %d times in %s; include more surrounding lines", n, path), Code: 1}
		}
		data = strings.Replace(cur, old, nw, 1)
	}
	if err := t.W.WriteFile(ctx, path, []byte(data)); err != nil {
		return Result{Out: "error: " + err.Error(), Code: 1}
	}
	d := sandbox.UnifiedDiff(path, string(before), data, rerr != nil, false)
	return Result{Out: "edited " + path + "\n" + Clip(d, 40, 3000), Value: path}
}

// Run runs a shell command in the project directory. The output shows
// stdout, then stderr marked as such, then the exit code when it is not 0.
func (t *Tools) Run(ctx context.Context, cmd string) (Result, error) {
	r, err := t.W.Exec(ctx, cmd, sandbox.ExecOptions{Timeout: t.Lim.Timeout})
	if err != nil {
		return Result{}, err
	}
	if _, err := t.W.Sync(ctx); err != nil {
		return Result{}, fmt.Errorf("sync: %w", err)
	}
	return Result{Out: FormatRun(r, t.Lim), Code: r.ExitCode, Value: strings.TrimRight(r.Stdout, "\n")}, nil
}

// FormatRun is the one way a command's outcome is shown.
func FormatRun(r sandbox.Result, lim Limits) string {
	lim = lim.withDefaults()
	var o strings.Builder
	if s := strings.TrimRight(r.Stdout, "\n"); s != "" {
		o.WriteString(Clip(s, lim.OutLines, lim.OutChars))
	}
	if s := strings.TrimRight(r.Stderr, "\n"); s != "" {
		if o.Len() > 0 {
			o.WriteString("\n")
		}
		o.WriteString("[stderr]\n" + Clip(s, lim.OutLines/2, lim.OutChars/2))
	}
	if r.TimedOut {
		fmt.Fprintf(&o, "\n[timed out after %s]", lim.Timeout)
	}
	if r.ExitCode != 0 {
		fmt.Fprintf(&o, "\n[exit code %d]", r.ExitCode)
	}
	if o.Len() == 0 {
		return "(no output)"
	}
	return strings.TrimLeft(o.String(), "\n")
}

// Clip keeps the first and last lines (and characters) of s and says how
// much of the middle is left out: the start says what a command did, the
// end how it ended (the exception of a traceback, a test summary).
func Clip(s string, lines, chars int) string {
	if lines > 0 {
		ls := strings.Split(s, "\n")
		if len(ls) > lines {
			h := lines / 2
			t := lines - h
			s = strings.Join(ls[:h], "\n") + fmt.Sprintf("\n[... %d lines left out ...]\n", len(ls)-lines) + strings.Join(ls[len(ls)-t:], "\n")
		}
	}
	if chars > 0 && len(s) > chars {
		h := chars / 2
		s = s[:h] + fmt.Sprintf("\n[... %d characters left out ...]\n", len(s)-chars) + s[len(s)-(chars-h):]
	}
	return strings.ToValidUTF8(s, "")
}

// RelPath makes a path relative to the project directory.
func RelPath(p string) string {
	p = strings.TrimSpace(p)
	p = strings.TrimPrefix(p, "/work/")
	p = strings.TrimPrefix(p, "./")
	return strings.TrimLeft(p, "/")
}

var numPrefix = regexp.MustCompile(`^\s*\d+\t`)

// StripNumbers removes "N<TAB>" prefixes copied from read output, when every
// non-empty line has one.
func StripNumbers(s string) string {
	lines := strings.Split(s, "\n")
	n := 0
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		if !numPrefix.MatchString(l) {
			return s
		}
		n++
	}
	if n == 0 {
		return s
	}
	for i, l := range lines {
		lines[i] = numPrefix.ReplaceAllString(l, "")
	}
	return strings.Join(lines, "\n")
}

// KeepsMost: the new content keeps at least 80% of the old file's non-empty
// lines (a whole-file write that drops most of a file is a mistake).
func KeepsMost(old, nw string) bool {
	have := map[string]int{}
	for _, l := range strings.Split(nw, "\n") {
		have[strings.TrimSpace(l)]++
	}
	total, kept := 0, 0
	for _, l := range strings.Split(old, "\n") {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		total++
		if have[l] > 0 {
			have[l]--
			kept++
		}
	}
	return total == 0 || kept*5 >= total*4
}

// matchLoose finds old in cur ignoring trailing spaces on each line; it
// returns the exact text of cur that matched once, or "".
func matchLoose(cur, old string) string {
	norm := func(s string) []string {
		ls := strings.Split(s, "\n")
		for i := range ls {
			ls[i] = strings.TrimRight(ls[i], " \t")
		}
		return ls
	}
	cl := strings.Split(cur, "\n")
	cn, ol := norm(cur), norm(strings.Trim(old, "\n"))
	if len(ol) == 0 {
		return ""
	}
	found := ""
	for i := 0; i+len(ol) <= len(cn); i++ {
		ok := true
		for j := range ol {
			if cn[i+j] != ol[j] {
				ok = false
				break
			}
		}
		if ok {
			if found != "" {
				return "" // ambiguous
			}
			found = strings.Join(cl[i:i+len(ol)], "\n")
		}
	}
	return found
}
