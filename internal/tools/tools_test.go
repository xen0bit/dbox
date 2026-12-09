package tools

import (
	"context"
	"fmt"
	"io/fs"
	"strings"
	"testing"

	"github.com/xen0bit/dbox/internal/sandbox"
)

type fakeWS struct {
	files map[string]string
	exec  func(cmd string) sandbox.Result
}

func (f *fakeWS) Exec(_ context.Context, cmd string, _ sandbox.ExecOptions) (sandbox.Result, error) {
	if f.exec == nil {
		return sandbox.Result{ExitCode: 1}, nil
	}
	return f.exec(cmd), nil
}
func (f *fakeWS) ReadFile(p string) ([]byte, error) {
	s, ok := f.files[p]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return []byte(s), nil
}
func (f *fakeWS) WriteFile(_ context.Context, p string, b []byte) error {
	f.files[p] = string(b)
	return nil
}
func (f *fakeWS) Sync(context.Context) ([]string, error) { return nil, nil }

func long(n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	return b.String()
}

var ctx = context.Background()

func TestReadPages(t *testing.T) {
	tl := New(&fakeWS{files: map[string]string{"a.txt": long(3000)}}, Limits{})
	r := tl.Read(ctx, "./a.txt", 0, 0)
	if !r.OK() || !strings.HasPrefix(r.Out, "Read file a.txt, lines 1-2000\n1: line 1\n") ||
		!strings.HasSuffix(r.Out, "2000: line 2000\n[Output truncated. Continue reading with offset: 2001]") {
		t.Fatalf("%q … %q", r.Out[:60], r.Out[len(r.Out)-80:])
	}
	r = tl.Read(ctx, "a.txt", 2990, 0)
	if !strings.HasPrefix(r.Out, "Read file a.txt, lines 2990-3000\n2990: line 2990") || strings.Contains(r.Out, "truncated") {
		t.Fatal(r.Out)
	}
	r = tl.Read(ctx, "a.txt", 10, 2)
	if r.Out != "Read file a.txt, lines 10-11\n10: line 10\n11: line 11\n[Output truncated. Continue reading with offset: 12]" {
		t.Fatal(r.Out)
	}
	if r := tl.Read(ctx, "a.txt", 5000, 2); !strings.Contains(r.Out, "(offset 5000 is past the end; the file has 3000 lines)") || !strings.Contains(r.Out, "3000: line 3000") {
		t.Fatal(r.Out)
	}
	if r := tl.Read(ctx, "nope", 0, 0); r.OK() || r.Out != "File not found: nope" {
		t.Fatal(r.Out)
	}
}

func TestReadDirectory(t *testing.T) {
	ws := &fakeWS{files: map[string]string{}, exec: func(cmd string) sandbox.Result {
		if strings.Contains(cmd, "'src'") {
			return sandbox.Result{Stdout: "a.go\nlib/\n"}
		}
		return sandbox.Result{ExitCode: 1}
	}}
	r := New(ws, Limits{}).Read(ctx, "src", 0, 0)
	if r.Out != "Read directory src, entries 1-2\na.go\nlib/" {
		t.Fatal(r.Out)
	}
}

func TestEditTiers(t *testing.T) {
	cases := []struct {
		name, src, old, new, want string
		all                       bool
		fail                      string
	}{
		{name: "exact", src: "a\nb\nc\n", old: "b", new: "B", want: "a\nB\nc\n"},
		{name: "typographic quotes", src: "say(“hi”)\n", old: `say("hi")`, new: `say("yo")`, want: "say(\"yo\")\n"},
		{name: "en dash", src: "a – b\n", old: "a - b", new: "a + b", want: "a + b\n"},
		{name: "trailing whitespace", src: "x = 1   \ny = 2\n", old: "x = 1\ny = 2", new: "x = 3\ny = 4", want: "x = 3\ny = 4\n"},
		{name: "crlf kept", src: "a\r\nb\r\nc\r\n", old: "a\nb", new: "a\nB\nb2", want: "a\r\nB\r\nb2\r\nc\r\n"},
		{name: "endings only", src: "a\r\nb\n", old: "a\r\n", new: "a\n", want: "a\nb\n"},
		{name: "multiple", src: "x\nx\n", old: "x", new: "y", fail: "Found 2 matches for oldString"},
		{name: "replaceAll", src: "x\nx\n", old: "x", new: "y", all: true, want: "y\ny\n"},
		{name: "missing", src: "abc\n", old: "zzz", new: "q", fail: "Could not find oldString in f"},
		{name: "same", src: "abc\n", old: "a", new: "a", fail: "No changes to apply: oldString and newString are identical."},
		{name: "empty old", src: "abc\n", old: "", new: "a", fail: "oldString must not be empty"},
	}
	for _, c := range cases {
		ws := &fakeWS{files: map[string]string{"f": c.src}}
		r := New(ws, Limits{}).Edit(ctx, "f", c.old, c.new, c.all)
		if c.fail != "" {
			if r.OK() || !strings.Contains(r.Out, c.fail) {
				t.Errorf("%s: want failure %q, got %q", c.name, c.fail, r.Out)
			}
			continue
		}
		if !r.OK() || ws.files["f"] != c.want || !strings.HasPrefix(r.Out, "Edited f (") {
			t.Errorf("%s: %q -> %q (%s)", c.name, c.src, ws.files["f"], r.Out)
		}
	}
}

func TestEditMissHint(t *testing.T) {
	src := "func main() {\n\tfmt.Println(\"hello\")\n\treturn\n}\n"
	ws := &fakeWS{files: map[string]string{"m.go": src}}
	r := New(ws, Limits{}).Edit(ctx, "m.go", "func main() {\n    fmt.Println(\"hello\")\n  return", "x", false)
	if r.OK() || !strings.Contains(r.Out, "The closest lines in the file:\n1: func main() {\n2: \tfmt.Println(\"hello\")") {
		t.Fatal(r.Out)
	}
}

func TestWrite(t *testing.T) {
	ws := &fakeWS{files: map[string]string{"c.ini": "x\n"}}
	tl := New(ws, Limits{})
	if r := tl.Write(ctx, "c.ini", "y\n"); !r.OK() || !strings.HasPrefix(r.Out, "Wrote file successfully: c.ini") || ws.files["c.ini"] != "y\n" {
		t.Fatal(r.Out)
	}
	if r := tl.Write(ctx, "d/new.txt", "hi"); !r.OK() || !strings.HasPrefix(r.Out, "Created file successfully: d/new.txt") || ws.files["d/new.txt"] != "hi" {
		t.Fatal(r.Out)
	}
}

func TestBashShowsTailAndExit(t *testing.T) {
	tb := "Traceback (most recent call last):\n" + long(200) + "KeyError: 'tags'"
	ws := &fakeWS{exec: func(string) sandbox.Result { return sandbox.Result{Stderr: tb, ExitCode: 1} }}
	r, err := New(ws, Limits{}).Bash(ctx, "python3 x.py", 0)
	if err != nil || r.OK() {
		t.Fatal(err, r)
	}
	for _, want := range []string{"[stderr]", "Traceback", "KeyError: 'tags'", "lines left out", "[exit code 1]"} {
		if !strings.Contains(r.Out, want) {
			t.Fatalf("missing %q in\n%s", want, r.Out)
		}
	}
}

func TestBackgrounds(t *testing.T) {
	for cmd, want := range map[string]bool{
		"cd x && python3 main.py &": true, "python3 a.py & ": true, "python3 a.py &;": true,
		"nohup python3 a.py > log 2>&1": true, "cd x && nohup python3 a.py": true,
		"go build ./... && go test ./...": false, "ls 2>&1 | head": false, "echo 'a & b'": false,
	} {
		if Backgrounds(cmd) != want {
			t.Errorf("%q: want %v", cmd, want)
		}
	}
}
