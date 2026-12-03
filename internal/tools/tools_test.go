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

func TestReadHeadAndRange(t *testing.T) {
	tl := New(&fakeWS{files: map[string]string{"a.txt": long(300)}}, Limits{})
	r := tl.Read(context.Background(), "./a.txt", 0, 0)
	if !r.OK() || !strings.HasPrefix(r.Out, "1\tline 1\n") || !strings.Contains(r.Out, "[shown lines 1-150 of 300;") {
		t.Fatalf("%q", r.Out[len(r.Out)-80:])
	}
	r = tl.Read(context.Background(), "a.txt", 290, 0)
	if !strings.HasPrefix(r.Out, "290\tline 290") || !strings.Contains(r.Out, "300\tline 300") {
		t.Fatal(r.Out)
	}
	if r := tl.Read(context.Background(), "nope", 0, 0); r.OK() {
		t.Fatal("missing file read ok")
	}
}

func TestWrite(t *testing.T) {
	ws := &fakeWS{files: map[string]string{"c.ini": "[a]\nx = 1\ny = 2\n"}}
	tl := New(ws, Limits{})
	if r := tl.Write(context.Background(), "c.ini", "2\tx = 1", "x = 5"); !r.OK() || ws.files["c.ini"] != "[a]\nx = 5\ny = 2\n" {
		t.Fatal(r.Out, ws.files["c.ini"])
	}
	if r := tl.Write(context.Background(), "c.ini", "", "only this"); r.OK() {
		t.Fatal("whole-file overwrite dropping most lines was allowed")
	}
	if r := tl.Write(context.Background(), "new.txt", "", "hi"); !r.OK() || ws.files["new.txt"] != "hi\n" {
		t.Fatal(r.Out)
	}
	if r := tl.Write(context.Background(), "c.ini", "zzz", "q"); r.OK() {
		t.Fatal("missing old text accepted")
	}
}

func TestRunShowsTailAndExit(t *testing.T) {
	tb := "Traceback (most recent call last):\n" + long(200) + "KeyError: 'tags'"
	ws := &fakeWS{exec: func(string) sandbox.Result { return sandbox.Result{Stderr: tb, ExitCode: 1} }}
	r, err := New(ws, Limits{}).Run(context.Background(), "python3 x.py")
	if err != nil || r.OK() {
		t.Fatal(err, r)
	}
	for _, want := range []string{"[stderr]", "Traceback", "KeyError: 'tags'", "lines left out", "[exit code 1]"} {
		if !strings.Contains(r.Out, want) {
			t.Fatalf("missing %q in\n%s", want, r.Out)
		}
	}
}
