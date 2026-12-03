package lib

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xen0bit/dbox/internal/decide"
	"github.com/xen0bit/dbox/internal/sandbox"
	"github.com/xen0bit/dbox/internal/tools"
	"gopkg.in/yaml.v3"
)

// fake answers choices by picking the option sharing the most words with the
// request, nouls yes, and spans with the configured text.
type fake struct{ span string }

func (f fake) Ask(_ context.Context, state any, qs map[string]any) (*decide.Answers, error) {
	st := state.(map[string]any)
	req := strings.ToLower(st["request"].(string))
	out := map[string]any{}
	for id, q := range qs {
		m := q.(map[string]any)
		switch m["type"] {
		case "choice":
			ps := map[string]any{}
			best, bs := "", -1
			for k := range m["criteria"].(map[string]any) {
				s := 0
				for _, w := range strings.FieldsFunc(strings.ToLower(k), func(r rune) bool { return r == ' ' || r == '\t' || r == '/' || r == '.' || r == '_' || r == '=' }) {
					if len(w) > 2 && strings.Contains(req, w) {
						s++
					}
				}
				if s > bs {
					best, bs = k, s
				}
			}
			for k := range m["criteria"].(map[string]any) {
				ps[k] = 0.0
			}
			ps[best] = 0.9
			out[id] = map[string]any{"type": "choice", "probabilities": ps}
		case "noul":
			out[id] = map[string]any{"type": "noul", "noul": 0.9}
		case "text":
			out[id] = map[string]any{"type": "text", "text": f.span, "span_prob": 0.8, "found": 0.9}
		}
	}
	return &decide.Answers{Raw: out}, nil
}

// fakeWS is a workspace for the real tools: files in memory, one command.
type fakeWS struct{ files map[string]string }

func (f *fakeWS) Exec(_ context.Context, cmd string, _ sandbox.ExecOptions) (sandbox.Result, error) {
	if cmd == "ls config/*.ini" {
		return sandbox.Result{Stdout: "config/dev.ini\nconfig/prod.ini\nconfig/staging.ini\n"}, nil
	}
	return sandbox.Result{ExitCode: 1}, nil
}
func (f *fakeWS) ReadFile(p string) ([]byte, error) {
	s, ok := f.files[p]
	if !ok {
		return nil, os.ErrNotExist
	}
	return []byte(s), nil
}
func (f *fakeWS) WriteFile(_ context.Context, p string, b []byte) error {
	f.files[p] = string(b)
	return nil
}
func (f *fakeWS) Sync(context.Context) ([]string, error) { return nil, nil }

const lookup = `
procedure: config-lookup
version: v01
examples: ["What's the database pool size in staging?"]
nodes:
  - id: env
    choice: "Which config file is for the environment the request names?"
    options: {run: "ls config/*.ini"}
  - id: file
    read: "{env}"
  - id: line
    choice: "Which line of the file sets the setting the request asks about?"
    options: {lines_of: file}
  - reply: "{line|key} is {line|value} in {env}."
`

const change = `
procedure: config-change
version: v01
examples: ["Set the cache TTL in staging to 600 seconds."]
nodes:
  - id: env
    choice: "Which config file is for the environment the request names?"
    options: {run: "ls config/*.ini"}
  - id: file
    read: "{env}"
  - id: line
    choice: "Which line sets the setting the request wants changed?"
    options: {lines_of: file}
  - id: value
    span: "The new value the request asks for"
  - write: {path: "{env}", old: "{line|line}", new: "{line|key} = {value}"}
  - reply: "Set {line|key} to {value} in {env}."
`

func parse(t *testing.T, s string) *Procedure {
	var p Procedure
	if err := yaml.Unmarshal([]byte(s), &p); err != nil {
		t.Fatal(err)
	}
	return &p
}

func fixture() (*tools.Tools, *fakeWS) {
	ws := &fakeWS{files: map[string]string{
		"config/staging.ini": "[database]\npool_size = 20\n[cache]\nttl_s = 300\n",
		"config/prod.ini":    "[database]\npool_size = 50\n",
		"config/dev.ini":     "[database]\npool_size = 5\n",
	}}
	return tools.New(ws, tools.Limits{}), ws
}

func tl() *tools.Tools { t, _ := fixture(); return t }

func TestWalkLookup(t *testing.T) {
	r, err := Walk(context.Background(), parse(t, lookup), "What's the database pool_size in staging?", fake{}, tl())
	if err != nil {
		t.Fatal(err)
	}
	if !r.Done || r.Reply != "pool_size is 20 in config/staging.ini." {
		t.Fatalf("%+v", r)
	}
}

func TestWalkChange(t *testing.T) {
	ft, ws := fixture()
	r, err := Walk(context.Background(), parse(t, change), "Set the ttl_s in staging to 600", fake{span: "600"}, ft)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Done || !strings.Contains(ws.files["config/staging.ini"], "ttl_s = 600") || strings.Contains(ws.files["config/staging.ini"], "300") {
		t.Fatalf("%+v\n%s", r, ws.files["config/staging.ini"])
	}
}

func TestWalkStopsWhenUnsure(t *testing.T) {
	p := parse(t, change)
	r, _ := Walk(context.Background(), p, "Set the ttl_s in staging to 600", fake{span: ""}, tl())
	if r.Done || r.StuckAt != "value" {
		t.Fatalf("%+v", r)
	}
}

func TestFillFilters(t *testing.T) {
	v := map[string]string{"a": "12\tttl_s = 300", "g": "app/x.py:3:__version__ = \"2.4.1\""}
	for in, want := range map[string]string{
		"{a|line}": "ttl_s = 300", "{a|key}": "ttl_s", "{a|value}": "300", "{a|lineno}": "12",
		"{g|path}": "app/x.py", "{g|lineno}": "3", "{g|value}": `"2.4.1"`, "{missing}": "{missing}",
	} {
		if got := Fill(in, v); got != want {
			t.Errorf("%s: got %q want %q", in, got, want)
		}
	}
}

func TestSaveLoadLatest(t *testing.T) {
	d := t.TempDir()
	p := parse(t, lookup)
	if err := Save(d, p); err != nil {
		t.Fatal(err)
	}
	p2 := parse(t, lookup)
	p2.Version, p2.Parent = "v02", "v01"
	Save(d, p2)
	ps, err := Load(d)
	if err != nil || len(ps) != 1 || ps[0].Version != "v02" {
		t.Fatalf("%v %+v", err, ps)
	}
	if _, err := os.Stat(filepath.Join(d, "config-lookup", "v01.yaml")); err != nil {
		t.Fatal("old version not kept")
	}
}

func TestLint(t *testing.T) {
	good := parse(t, change)
	good.Examples = append(good.Examples, "Change prod's database pool size to 64.", "Use 8 workers in dev.")
	good.Entry = []Node{{Noul: "Does the request ask to change one setting in one environment's config?"}}
	if errs := Lint(good, "Set the cache TTL in staging to 600 seconds."); len(errs) > 0 {
		t.Fatalf("good procedure flagged: %v", errs)
	}
	bad := parse(t, change)
	bad.Examples = good.Examples
	bad.Entry = good.Entry
	bad.Nodes[1].Read = "config/staging.ini" // the environment written literally
	bad.Nodes[4].Write.New = "ttl_s = 600"
	errs := Lint(bad, "Set the cache TTL in staging to 600 seconds.")
	j := strings.Join(errs, "\n")
	if !strings.Contains(j, `"staging"`) || !strings.Contains(j, `"600"`) {
		t.Fatalf("literal values not caught: %v", errs)
	}
	if errs := Lint(&Procedure{Name: "X y"}, "q"); len(errs) < 3 {
		t.Fatalf("empty procedure: %v", errs)
	}
}

func TestLintEvidence(t *testing.T) {
	p := parse(t, lookup)
	p.Examples = append(p.Examples, "Which port does prod use?", "What is the cache TTL in dev?")
	p.Entry = []Node{{Noul: "Does the request ask for one setting's value?"}}
	p.Nodes[3].Reply = "The database setting {line|key} is {line|value}."
	ev := "[database]\npool_size = 20\n"
	if errs := LintWith(p, "What's the database pool size in staging?", "[server]\nport = 1\n"); len(errs) > 0 {
		t.Fatalf("wording flagged without evidence: %v", errs)
	}
	if errs := LintWith(p, "What's the database pool size in staging?", ev); len(errs) == 0 {
		t.Fatal("a project word in the reply was not flagged")
	}
}

func TestReplyFilterMustApply(t *testing.T) {
	p := parse(t, lookup)
	p.Nodes[3].Reply = "{line|value} (set in {line|path})"
	r, _ := Walk(context.Background(), p, "What's the database pool_size in staging?", fake{}, tl())
	if r.Done || !strings.Contains(r.Why, "{line|path}") {
		t.Fatalf("%+v", r)
	}
	if v, _ := fillChecked("{f|path}", map[string]string{"f": "config/dev.ini"}); v != "config/dev.ini" {
		t.Fatal(v)
	}
}

func TestFieldFilter(t *testing.T) {
	v := map[string]string{"l": "12\t2026-11-17T20:04:24 refresh-cache FAILED 23.4s"}
	if got := Fill("{l|field1} {l|field3}", v); got != "2026-11-17T20:04:24 FAILED" {
		t.Fatal(got)
	}
}

func TestGatesPass(t *testing.T) {
	p := parse(t, lookup)
	p.Entry = []Node{{Noul: "Does the request ask for one setting's value?"}}
	ok, err := GatesPass(context.Background(), p, "What's the port?", fake{})
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
}

func TestBareGrepLine(t *testing.T) {
	for _, c := range [][3]string{
		{"line", "1499:2026-11-17 05:43:17 refresh-cache FAILED", "2026-11-17 05:43:17 refresh-cache FAILED"},
		{"lineno", "1499:2026-11-17 x", "1499"},
		{"field1", "1499:2026-11-17 05:43:17 x", "2026-11-17"},
		{"line", "12:30:00 started", "12:30:00 started"},
		{"line", "src/a.py:7:x = 1", "x = 1"},
		{"field1", "2026-11-17T20:04:24 refresh-cache FAILED 23.4s", "2026-11-17T20:04:24"},
		{"field1", "2026-11-17 20:04:24 refresh-cache FAILED", "2026-11-17"},
		{"field1", "1447:2026-11-17T23:21:15 compact-db FAILED 25.4s", "2026-11-17T23:21:15"},
		{"line", "logs/runs.log:1447:2026-11-17T23:21:15 x", "2026-11-17T23:21:15 x"},
	} {
		if got, _ := filter(c[0], c[1]); got != c[2] {
			t.Errorf("%s(%q) = %q, want %q", c[0], c[1], got, c[2])
		}
	}
}
