// Package tools is the one implementation of dbox's four tools, modelled on
// opencode's: bash, read, edit and write, over the sandbox workspace. The
// LLM's calls and the suggestions it takes from d1 both run through it.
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

// Result is one tool call's outcome. Out is what the LLM sees; Code is 0
// on success.
type Result struct {
	Out  string
	Code int
}

// OK reports success.
func (r Result) OK() bool { return r.Code == 0 }

// Limits bound what a tool shows.
type Limits struct {
	ReadLines int           // lines a read shows (default 2000, opencode's MAX_READ_LINES)
	ReadBytes int           // bytes a read shows (default 50 KiB, opencode's MAX_READ_BYTES)
	LineChars int           // characters of one line a read shows (default 2000)
	OutLines  int           // lines a command's output shows, head and tail (default 120)
	OutChars  int           // characters, head and tail (default 12000)
	Timeout   time.Duration // per command (default 2m, opencode's default)
}

func (l Limits) withDefaults() Limits {
	if l.ReadLines == 0 {
		l.ReadLines = 2000
	}
	if l.ReadBytes == 0 {
		l.ReadBytes = 50 * 1024
	}
	if l.LineChars == 0 {
		l.LineChars = 2000
	}
	if l.OutLines == 0 {
		l.OutLines = 120
	}
	if l.OutChars == 0 {
		l.OutChars = 12000
	}
	if l.Timeout == 0 {
		l.Timeout = 2 * time.Minute
	}
	return l
}

// Tools runs the four tools on a workspace.
type Tools struct {
	W   Workspace
	Lim Limits
}

// New returns tools over w.
func New(w Workspace, lim Limits) *Tools { return &Tools{W: w, Lim: lim.withDefaults()} }

// Descriptions are the model-facing tool descriptions, after opencode's.
const (
	ReadDescription = "Read the contents of a file or directory. " +
		"Each text line is prefixed by its 1-based line number as <line>: <content>. The prefix is for reference and is not part of the file content. Directory entries are returned one per line. " +
		"Use offset and limit to read large files or directories in sections. Prefer one larger read over many small slices, and use grep (through bash) to find specific content in large files."
	EditDescription = "Edit the contents of a file by finding and replacing exact text. " +
		"When editing text from Read output, preserve the exact indentation (tabs or spaces) and omit the line-number prefix, such as `1: `. Never include the prefix in oldString or newString. " +
		"Write line breaks as \\n; the file's existing CRLF or LF line endings are matched and preserved. " +
		"If there is no exact match, the edit retries while ignoring typographic quote, dash, and space variants, then trailing whitespace on each line. " +
		"The edit fails if oldString is not found. By default, oldString must identify a UNIQUE location. Multiple matches FAIL unless replaceAll is true. " +
		"Add more surrounding context to disambiguate, or set replaceAll to true to replace every occurrence. Use replaceAll when the change should apply to every occurrence, such as renaming a variable."
	WriteDescription = "Writes a file to the local filesystem, overwriting if one exists.\n\n" +
		"Missing parent directories are created automatically.\n\n" +
		"Use this tool to create new files or overwrite existing files. For partial changes, use the edit tool instead."
	BashDescription = "Executes one bash command in the project directory (/work) and returns its output: stdout, then stderr, then the exit code when it is not 0. " +
		"The command really runs in a Linux sandbox; the project is the current directory. Long output is clipped, keeping the head and tail. " +
		"Use it for git, builds, tests, searching (rg, grep, find), listing and running programs. " +
		"Commands that background (&, nohup) are refused: use `timeout N` to try a server. " +
		"Give a short description of what the command does, in 5-10 words."
)

// Read shows a file as "N: line" from line offset (1-based; 0 means 1), at
// most limit lines (0: the cap), or a directory's entries one per line.
func (t *Tools) Read(ctx context.Context, path string, offset, limit int) Result {
	path = RelPath(path)
	b, err := t.W.ReadFile(path)
	if err != nil {
		if ents, ok := t.dir(ctx, path); ok {
			return t.readDir(path, ents, offset, limit)
		}
		return Result{Out: "File not found: " + path, Code: 1}
	}
	text := strings.ReplaceAll(string(b), "\r\n", "\n")
	if text == "" {
		return Result{Out: "Read file " + path + ", 0 lines"}
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	total := len(lines)
	if limit <= 0 || limit > t.Lim.ReadLines {
		limit = t.Lim.ReadLines
	}
	start := offset
	if start < 1 {
		start = 1
	}
	pastEnd := ""
	if start > total {
		// a page past the end is the file's tail, as opencode returns it
		pastEnd = fmt.Sprintf(" (offset %d is past the end; the file has %d %s)", offset, total, plural(total, "line"))
		start = max(1, total-limit+1)
	}
	var body []string
	size := 0
	end := start - 1
	for i := start; i <= total && i-start < limit; i++ {
		l := lines[i-1]
		if len(l) > t.Lim.LineChars {
			l = l[:t.Lim.LineChars] + fmt.Sprintf("… [line %d is %d characters; only its first %d are shown]", i, len(lines[i-1]), t.Lim.LineChars)
		}
		row := fmt.Sprintf("%d: %s", i, l)
		if len(body) > 0 && size+len(row)+1 > t.Lim.ReadBytes {
			break
		}
		body = append(body, row)
		size += len(row) + 1
		end = i
	}
	head := fmt.Sprintf("Read file %s, lines %d-%d", path, start, end) + pastEnd
	out := append([]string{head}, body...)
	if end < total && pastEnd == "" {
		out = append(out, fmt.Sprintf("[Output truncated. Continue reading with offset: %d]", end+1))
	}
	return Result{Out: strings.ToValidUTF8(strings.Join(out, "\n"), "�")}
}

// dir lists a directory's entries (directories end in /), when path is one.
func (t *Tools) dir(ctx context.Context, path string) ([]string, bool) {
	p := path
	if p == "" {
		p = "."
	}
	r, err := t.W.Exec(ctx, "test -d "+sandbox.ShQuote(p)+" && ls -1Ap -- "+sandbox.ShQuote(p), sandbox.ExecOptions{Timeout: 10 * time.Second})
	if err != nil || r.ExitCode != 0 {
		return nil, false
	}
	var ents []string
	for _, l := range strings.Split(strings.TrimRight(r.Stdout, "\n"), "\n") {
		if l != "" {
			ents = append(ents, l)
		}
	}
	return ents, true
}

func (t *Tools) readDir(path string, ents []string, offset, limit int) Result {
	if path == "" {
		path = "."
	}
	if limit <= 0 || limit > t.Lim.ReadLines {
		limit = t.Lim.ReadLines
	}
	start := max(offset, 1)
	if len(ents) == 0 || start > len(ents) {
		return Result{Out: "Read directory " + path + ", 0 entries"}
	}
	end := min(len(ents), start+limit-1)
	out := append([]string{fmt.Sprintf("Read directory %s, entries %d-%d", path, start, end)}, ents[start-1:end]...)
	if end < len(ents) {
		out = append(out, fmt.Sprintf("[Output truncated. Continue reading with offset: %d]", end+1))
	}
	return Result{Out: strings.Join(out, "\n")}
}

// Write creates or overwrites a file with content (the sandbox creates its
// parent directories).
func (t *Tools) Write(ctx context.Context, path, content string) Result {
	path = RelPath(path)
	before, rerr := t.W.ReadFile(path)
	if err := t.W.WriteFile(ctx, path, []byte(content)); err != nil {
		return Result{Out: "Unable to write " + path + ": " + err.Error(), Code: 1}
	}
	verb := "Wrote"
	if rerr != nil {
		verb = "Created"
	}
	d := sandbox.UnifiedDiff(path, string(before), content, rerr != nil, false)
	return Result{Out: verb + " file successfully: " + path + "\n" + Clip(d, 40, 3000)}
}

// Edit replaces oldString with newString in path, as opencode's edit does
// (see edit.go for the matching).
func (t *Tools) Edit(ctx context.Context, path, oldString, newString string, replaceAll bool) Result {
	path = RelPath(path)
	if oldString == newString {
		return Result{Out: "No changes to apply: oldString and newString are identical.", Code: 1}
	}
	if oldString == "" {
		return Result{Out: "oldString must not be empty. Use write to create or overwrite a file.", Code: 1}
	}
	b, err := t.W.ReadFile(path)
	if err != nil {
		if _, ok := t.dir(ctx, path); ok {
			return Result{Out: "Path is a directory, not a file: " + path, Code: 1}
		}
		return Result{Out: "File not found: " + path, Code: 1}
	}
	source := string(b)
	replaced, n, msg := EditText(source, oldString, newString, replaceAll)
	if msg != "" {
		if n == 0 {
			msg = "Could not find oldString in " + path + ". It must match exactly, including whitespace and indentation." + msg
		}
		return Result{Out: strings.ReplaceAll(msg, "{path}", path), Code: 1}
	}
	if err := t.W.WriteFile(ctx, path, []byte(replaced)); err != nil {
		return Result{Out: "Unable to edit " + path + ": " + err.Error(), Code: 1}
	}
	d := sandbox.UnifiedDiff(path, source, replaced, false, false)
	return Result{Out: fmt.Sprintf("Edited %s (%d %s)\n", path, n, plural(n, "replacement")) + Clip(d, 40, 3000)}
}

// Bash runs a command with bash in the project directory. The output shows
// stdout, then stderr marked as such, then the exit code when it is not 0.
// timeout 0 is the default.
func (t *Tools) Bash(ctx context.Context, cmd string, timeout time.Duration) (Result, error) {
	if timeout <= 0 {
		timeout = t.Lim.Timeout
	}
	if Backgrounds(cmd) {
		// the command's output stays open, so the call would wait out its
		// timeout and report nothing
		return Result{Out: "Not run: commands cannot be sent to the background here (one command runs at a time, and it must finish). To try a server or other long-running program, run it in the foreground under `timeout`, e.g. `timeout 5 python3 server.py`, or test its code directly without starting it.", Code: 2}, nil
	}
	r, err := t.W.Exec(ctx, cmd, sandbox.ExecOptions{Timeout: timeout})
	if err != nil {
		return Result{}, err
	}
	if _, err := t.W.Sync(ctx); err != nil {
		return Result{}, fmt.Errorf("sync: %w", err)
	}
	lim := t.Lim
	lim.Timeout = timeout
	return Result{Out: FormatRun(r, lim), Code: r.ExitCode}, nil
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
	if p == "/work" || p == "." {
		return ""
	}
	p = strings.TrimPrefix(p, "./")
	return strings.TrimLeft(p, "/")
}

func plural(n int, w string) string {
	if n == 1 {
		return w
	}
	return w + "s"
}

// Backgrounds: the command sends a process to the background (a trailing
// `&`, or nohup/setsid/disown).
func Backgrounds(cmd string) bool {
	c := strings.TrimSpace(cmd)
	for strings.HasSuffix(c, ";") {
		c = strings.TrimSpace(strings.TrimSuffix(c, ";"))
	}
	if strings.HasSuffix(c, "&") && !strings.HasSuffix(c, "&&") {
		return true
	}
	return backgroundRe.MatchString(c)
}

var backgroundRe = regexp.MustCompile(`(^|[;&|]\s*)(nohup|setsid|disown)\b|&\s*(;|$|\n)`)
