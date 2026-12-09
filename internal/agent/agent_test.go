package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/xen0bit/dbox/internal/cache"
	"github.com/xen0bit/dbox/internal/decide"
	"github.com/xen0bit/dbox/internal/llm"
	"github.com/xen0bit/dbox/internal/sandbox"
	"github.com/xen0bit/dbox/internal/tools"
)

func call(name string, args map[string]any) llm.ChatReply {
	b, _ := json.Marshal(args)
	return llm.ChatReply{Calls: []llm.ToolCall{{ID: "c1", Name: name, Args: string(b)}}}
}

func open(t *testing.T) *sandbox.Workspace {
	t.Helper()
	wasm, err := sandbox.FindWasm()
	if err != nil {
		t.Skip("no sandbox image:", err)
	}
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "config"), 0o755)
	for name, s := range map[string]string{
		"staging.ini": "[database]\npool_size = 20\n[cache]\nttl_s = 300\n",
		"prod.ini":    "[database]\npool_size = 50\n[cache]\nttl_s = 900\n",
	} {
		os.WriteFile(filepath.Join(dir, "config", name), []byte(s), 0o644)
	}
	for name, s := range map[string]string{
		"main.py":  "print('hi')\n",
		"other.py": "print('there')\n",
	} {
		os.WriteFile(filepath.Join(dir, name), []byte(s), 0o644)
	}
	w, err := sandbox.Open(context.Background(), sandbox.Config{Wasm: wasm, HostDir: dir, CacheDir: filepath.Join(os.TempDir(), "dbox-test-wazero")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	return w
}

type cutOffLLM struct {
	calls int
	saw   string
}

func (c *cutOffLLM) Chat(ctx context.Context, msgs []llm.Msg, tools []llm.Tool, temperature float64, seed, maxTokens int) (llm.ChatReply, error) {
	c.calls++
	if c.calls == 1 {
		return llm.ChatReply{}, errors.New(`llm: chat: 500 Internal Server Error: {"error":{"code":500,"message":"Failed to parse tool call arguments as JSON: [json.exception.parse_error.101] ..."}}`)
	}
	c.saw = msgs[len(msgs)-1].Content
	return llm.ChatReply{Text: "Wrote it in parts."}, nil
}

func TestCutOffCallRecovers(t *testing.T) {
	c := &cutOffLLM{}
	a := New(Config{LLM: c, W: open(t)})
	reply, err := a.Turn(context.Background(), "Write a big file")
	if err != nil || reply != "Wrote it in parts." {
		t.Fatalf("reply %q err %v", reply, err)
	}
	if !strings.Contains(c.saw, "cut off") {
		t.Fatalf("the LLM was not told its call was cut off; last message %q", c.saw)
	}
}

// cutWriteLLM writes a file in one call that runs past the reply limit
// (the arguments end mid-string, finish_reason "length"), then continues.
type cutWriteLLM struct {
	calls int
	saw   []llm.Msg
}

func (c *cutWriteLLM) Chat(ctx context.Context, msgs []llm.Msg, tools []llm.Tool, temperature float64, seed, maxTokens int) (llm.ChatReply, error) {
	c.calls++
	c.saw = msgs
	if c.calls == 1 {
		return llm.ChatReply{Finish: "length", Calls: []llm.ToolCall{{ID: "w1", Name: "write",
			Args: `{"filePath": "app.py", "content": "import json\ndef main():\n    print(\"hi\")\ndef unfinish`}}}, nil
	}
	return llm.ChatReply{Text: "done"}, nil
}

func TestCutOffWriteKeepsLines(t *testing.T) {
	w := open(t)
	c := &cutWriteLLM{}
	a := New(Config{LLM: c, W: w})
	if _, err := a.Turn(context.Background(), "Write app.py"); err != nil {
		t.Fatal(err)
	}
	got, _ := w.ReadFile("app.py")
	if string(got) != "import json\ndef main():\n    print(\"hi\")\n" {
		t.Fatalf("app.py = %q", got)
	}
	var last, call string
	for _, m := range c.saw {
		for _, tc := range m.Calls {
			call = tc.Args
		}
		last = m.Content
	}
	if !json.Valid([]byte(call)) {
		t.Fatalf("the history keeps invalid arguments: %s", call)
	}
	if !strings.Contains(last, "first 3 lines of app.py") || !strings.Contains(last, `print("hi")`) {
		t.Fatalf("the LLM was not told where the file stops: %q", last)
	}
}

func TestPartialArgs(t *testing.T) {
	for in, want := range map[string]string{
		`{"filePath": "a.py", "content": "x\ny`:  "x\ny",
		`{"filePath": "a.py", "content": "x\\`:   "x\\",
		`{"filePath": "a.py", "content": "x\`:    "x",
		`{"filePath": "a.py", "content": "x\u00`: "x",
		`{"filePath": "a.py", "content": "x"}`:   "x",
	} {
		m := partialArgs(in)
		if m["filePath"] != "a.py" || m["content"] != want {
			t.Errorf("partialArgs(%q) = %q", in, m)
		}
	}
}

// The sandbox runs commands with bash, and the tools behave as opencode's
// over the real workspace.
func TestToolsInSandbox(t *testing.T) {
	w := open(t)
	ctx := context.Background()
	tl := tools.New(w, tools.Limits{})
	r, err := tl.Bash(ctx, `[[ 1 -eq 1 ]] && echo "bash $(cat <(echo ok))"`, 0)
	if err != nil || r.Out != "bash ok" {
		t.Fatalf("bash: %q %v", r.Out, err)
	}
	if r := tl.Read(ctx, "config", 0, 0); r.Out != "Read directory config, entries 1-2\nprod.ini\nstaging.ini" {
		t.Fatalf("read dir: %q", r.Out)
	}
	if r := tl.Read(ctx, "config/prod.ini", 2, 1); r.Out != "Read file config/prod.ini, lines 2-2\n2: pool_size = 50\n[Output truncated. Continue reading with offset: 3]" {
		t.Fatalf("read: %q", r.Out)
	}
	if r := tl.Edit(ctx, "config/prod.ini", "pool_size = 50", "pool_size = 64", false); !r.OK() {
		t.Fatalf("edit: %q", r.Out)
	}
	if r := tl.Write(ctx, "new/dir/x.txt", "hi\n"); !r.OK() {
		t.Fatalf("write: %q", r.Out)
	}
	r, _ = tl.Bash(ctx, "grep pool_size config/prod.ini; cat new/dir/x.txt", 0)
	if r.Out != "pool_size = 64\nhi" {
		t.Fatalf("after edits: %q", r.Out)
	}
}

// firstD1 is a decision model that prefers the first option (sorted) of
// every choice and says yes to every noul.
type firstD1 struct{}

func (firstD1) Ask(_ context.Context, _ any, qs map[string]any) (*decide.Answers, error) {
	out := map[string]any{}
	for id, q := range qs {
		m := q.(map[string]any)
		switch m["type"] {
		case "choice":
			var ks []string
			for k := range m["criteria"].(map[string]any) {
				ks = append(ks, k)
			}
			sort.Strings(ks)
			ps := map[string]any{}
			for i, k := range ks {
				ps[k] = 0.1 / float64(len(ks))
				if i == 0 {
					ps[k] = 0.9
				}
			}
			out[id] = map[string]any{"type": "choice", "probabilities": ps}
		case "noul":
			out[id] = map[string]any{"type": "noul", "noul": 0.9}
		}
	}
	return &decide.Answers{Raw: out}, nil
}

// steps is an LLM that answers with scripted replies and keeps every request.
type steps struct {
	replies []llm.ChatReply
	seen    [][]llm.Msg
	tools   [][]llm.Tool
}

func (s *steps) Chat(_ context.Context, msgs []llm.Msg, tools []llm.Tool, _ float64, _, _ int) (llm.ChatReply, error) {
	s.seen = append(s.seen, append([]llm.Msg(nil), msgs...))
	s.tools = append(s.tools, tools)
	if len(s.replies) == 0 {
		return llm.ChatReply{Text: "done"}, nil
	}
	r := s.replies[0]
	s.replies = s.replies[1:]
	return r, nil
}

// testCommand is an offerable routine call: the whitelist drops `ls`.
const testCommand = "python3 -m py_compile main.py && echo compiled"

func testShape() string {
	c, _ := cache.Generalize("bash", map[string]any{"command": testCommand}, "/work")
	return c.Shape
}

// cacheWith is a project library that has seen testCommand start a turn.
func cacheWith(t *testing.T) *cache.DB {
	t.Helper()
	db, err := cache.Open(filepath.Join(t.TempDir(), "library.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	args := map[string]any{"command": testCommand, "description": "Compile main.py"}
	c, _ := cache.Generalize("bash", args, "/work")
	if _, err := db.Observe(context.Background(), c, args, 0); err != nil {
		t.Fatal(err)
	}
	return db
}

func fate(db *cache.DB, shape string) (shown, taken, edited int) {
	db.SQL().QueryRow(`SELECT shown, taken, edited FROM template WHERE shape = ?`, shape).Scan(&shown, &taken, &edited)
	return
}

func TestDecisionTakesOffer(t *testing.T) {
	db := cacheWith(t)
	l := &steps{replies: []llm.ChatReply{call("decision", map[string]any{"id": 1}), {Text: "compiled"}}}
	a := New(Config{D: firstD1{}, LLM: l, W: open(t), Cache: db, Learn: true})
	reply, err := a.Turn(context.Background(), "compile the project")
	if err != nil || reply != "compiled" {
		t.Fatal(reply, err)
	}
	first := l.seen[0][len(l.seen[0])-1].Content
	if !strings.Contains(first, "1. bash: "+testCommand) {
		t.Fatalf("no offer with the request: %q", first)
	}
	out := l.seen[1][len(l.seen[1])-1].Content
	if !strings.Contains(out, "compiled") {
		t.Fatalf("the offered call did not run: %q", out)
	}
	if _, taken, _ := fate(db, testShape()); taken != 1 {
		t.Fatalf("taken %d", taken)
	}
	// the offered call counts as seen again, and a stale number is refused
	l.replies = []llm.ChatReply{call("decision", map[string]any{"id": 1}), {Text: "ok"}}
	a.Turn(context.Background(), "and again?")
	if got := l.seen[3][len(l.seen[3])-1].Content; !strings.Contains(got, "there is no offered call 1 now") {
		t.Fatalf("a stale number was taken: %q", got)
	}
}

func TestDecisionWithChange(t *testing.T) {
	db := cacheWith(t)
	l := &steps{replies: []llm.ChatReply{call("decision", map[string]any{"id": 1, "oldString": "main.py", "newString": "other.py"}), {Text: "ok"}}}
	a := New(Config{D: firstD1{}, LLM: l, W: open(t), Cache: db, Learn: true})
	if _, err := a.Turn(context.Background(), "compile the project"); err != nil {
		t.Fatal(err)
	}
	out := strings.Split(l.seen[1][len(l.seen[1])-1].Content, "<fast_decisions>")[0]
	if !strings.Contains(out, "compiled") || strings.Contains(out, "main.py") {
		t.Fatalf("the changed call did not run: %q", out)
	}
	if _, _, edited := fate(db, testShape()); edited != 1 {
		t.Fatalf("edited %d", edited)
	}
}

// The prompt cache holds within a turn: the tools never change, and each
// request extends the one before it.
func TestOffersKeepThePrefix(t *testing.T) {
	db := cacheWith(t)
	l := &steps{replies: []llm.ChatReply{
		call("bash", map[string]any{"command": testCommand, "description": "compile"}),
		call("read", map[string]any{"filePath": "config/prod.ini"}),
		{Text: "done"}}}
	a := New(Config{D: firstD1{}, LLM: l, W: open(t), Cache: db, Learn: true})
	if _, err := a.Turn(context.Background(), "compile the project"); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < len(l.seen); i++ {
		tb, _ := json.Marshal(l.tools[i])
		ta, _ := json.Marshal(l.tools[0])
		if string(tb) != string(ta) {
			t.Fatal("the tools changed between steps")
		}
		prev, cur := l.seen[i-1], l.seen[i]
		for j := range prev {
			pb, _ := json.Marshal(prev[j])
			cb, _ := json.Marshal(cur[j])
			if string(pb) != string(cb) {
				t.Fatalf("step %d changed message %d:\n%s\n%s", i, j, pb, cb)
			}
		}
	}
	// the LLM's own call of the offered command counts as taken
	if _, taken, _ := fate(db, testShape()); taken != 1 {
		t.Fatalf("taken %d", taken)
	}
}

// fnLLM answers each request with a function of what it sees.
type fnLLM func(msgs []llm.Msg) llm.ChatReply

func (f fnLLM) Chat(_ context.Context, msgs []llm.Msg, _ []llm.Tool, _ float64, _, _ int) (llm.ChatReply, error) {
	return f(msgs), nil
}

// An earlier edit is offered for revision and changed with decision: the
// change applies to its new text.
func TestDecisionRevisesEdit(t *testing.T) {
	db := cacheWith(t)
	a0 := map[string]any{"filePath": "/work/config/prod.ini", "oldString": "pool_size = 40", "newString": "pool_size = 50"}
	c, _ := cache.Generalize("edit", a0, "/work")
	if _, err := db.Observe(context.Background(), c, a0, 0); err != nil {
		t.Fatal(err)
	}
	const offer = `edit: config/prod.ini: "pool_size = 50" → "pool_size = 50"`
	var result string
	l := fnLLM(func(msgs []llm.Msg) llm.ChatReply {
		last := msgs[len(msgs)-1]
		if last.Role == "tool" {
			result = last.Content
			return llm.ChatReply{Text: "done"}
		}
		for _, line := range strings.Split(last.Content, "\n") {
			if strings.Contains(line, offer) {
				var id int
				fmt.Sscanf(line, "%d.", &id)
				return call("decision", map[string]any{"id": id, "oldString": "50", "newString": "75"})
			}
		}
		t.Fatalf("the earlier edit was not offered:\n%s", last.Content)
		return llm.ChatReply{}
	})
	w := open(t)
	a := New(Config{D: firstD1{}, LLM: l, W: w, Cache: db, Learn: true})
	if _, err := a.Turn(context.Background(), "set the prod pool size to 75"); err != nil {
		t.Fatal(err)
	}
	b, _ := w.ReadFile("config/prod.ini")
	if !strings.Contains(string(b), "pool_size = 75") {
		t.Fatalf("not revised (%q): %s", result, b)
	}
	if _, _, edited := fate(db, "⟨path⟩"); edited != 1 {
		t.Fatalf("edited %d", edited)
	}
}

func TestOneChange(t *testing.T) {
	for _, c := range []struct{ have, want, old, nw string }{
		{"go build ./...", "go build ./...", "", ""},
		{"pool_size = 50", "pool_size = 75", "50", "75"},
		{"python -m pytest tests/test_a.py -x", "python -m pytest tests/test_b.py -x", "test_a.py", "test_b.py"},
		{"wc -l main.go", "wc -l util.go", "main.go", "util.go"},
	} {
		old, nw, ok := oneChange(c.have, c.want)
		if !ok || old != c.old || nw != c.nw {
			t.Errorf("%q → %q: %q %q %v", c.have, c.want, old, nw, ok)
		}
	}
	for _, c := range [][2]string{
		{"ls", "git status --porcelain --branch"}, // most of it changed
		{"echo a a", "echo a b a"},                // the changed text is not unique
	} {
		if _, _, ok := oneChange(c[0], c[1]); ok {
			t.Errorf("%q → %q: taken as one change", c[0], c[1])
		}
	}
}

// An offered call the LLM writes itself is kept in the history as the
// decision that makes it.
func TestWrittenOfferKeptAsDecision(t *testing.T) {
	db := cacheWith(t)
	l := &steps{replies: []llm.ChatReply{
		call("bash", map[string]any{"command": "python3 -m py_compile other.py && echo compiled", "description": "compile"}), // one change from testCommand
		{Text: "done"}}}
	a := New(Config{D: firstD1{}, LLM: l, W: open(t), Cache: db, Learn: true})
	if _, err := a.Turn(context.Background(), "compile the project"); err != nil {
		t.Fatal(err)
	}
	msgs := l.seen[1]
	asst := msgs[len(msgs)-2]
	if len(asst.Calls) != 1 || asst.Calls[0].Name != "decision" || asst.Calls[0].Args != `{"id":1,"newString":"other.py","oldString":"main.py"}` {
		t.Fatalf("history keeps %+v", asst.Calls)
	}
	if out := msgs[len(msgs)-1].Content; !strings.Contains(out, "compiled") {
		t.Fatalf("the call did not run: %q", out)
	}
	if _, _, edited := fate(db, testShape()); edited != 1 {
		t.Fatalf("edited %d", edited)
	}
}

// forcing is an LLM that can start a reply: the forced step picks offer
// pick; free steps follow the script.
type forcing struct {
	steps
	pick   int
	forced int
}

func (f *forcing) ChatWith(_ context.Context, msgs []llm.Msg, _ []llm.Tool, _ float64, _, _ int, x llm.Extra) (llm.ChatReply, error) {
	f.forced++
	if x.Prefill != "P" || len(x.Stop) != 1 || x.Stop[0] != "S" {
		return llm.ChatReply{}, fmt.Errorf("bad extra %+v", x)
	}
	return call("decision", map[string]any{"id": f.pick}), nil
}

func (f *forcing) CallPrefix(context.Context, []llm.Tool, string, string) (string, string, error) {
	return "P", "S", nil
}

// routineCache is a library where testCommand succeeded twice (a routine
// call, which forcing may start).
func routineCache(t *testing.T) *cache.DB {
	db := cacheWith(t)
	args := map[string]any{"command": testCommand, "description": "Compile main.py"}
	c, _ := cache.Generalize("bash", args, "/work")
	db.Observe(context.Background(), c, args, 0)
	return db
}

func TestForcedDecision(t *testing.T) {
	db := routineCache(t)
	l := &forcing{steps: steps{replies: []llm.ChatReply{{Text: "compiled"}}}, pick: 1}
	a := New(Config{D: firstD1{}, LLM: l, W: open(t), Cache: db, Learn: true, Force: 0.5})
	reply, err := a.Turn(context.Background(), "compile the project")
	if err != nil || reply != "compiled" {
		t.Fatal(reply, err)
	}
	// forced at the first step; the command is not offered again in the
	// turn, so the second step is free
	if l.forced != 1 || len(l.seen) != 1 {
		t.Fatalf("forced %d, free %d", l.forced, len(l.seen))
	}
	if out := l.seen[0][len(l.seen[0])-1].Content; !strings.Contains(out, "compiled") {
		t.Fatalf("the offer did not run: %q", out)
	}
	// a pass (0) falls through to the free step
	l2 := &forcing{steps: steps{replies: []llm.ChatReply{{Text: "ok"}}}, pick: 0}
	a2 := New(Config{D: firstD1{}, LLM: l2, W: open(t), Cache: routineCache(t), Learn: true, Force: 0.5})
	if _, err := a2.Turn(context.Background(), "compile the project"); err != nil {
		t.Fatal(err)
	}
	if l2.forced != 1 || len(l2.seen) != 1 {
		t.Fatalf("pass: forced %d, free %d", l2.forced, len(l2.seen))
	}
}

// greedy takes the first offer of the latest block whenever it is forced.
type greedy struct {
	steps
	forced int
}

func (g *greedy) ChatWith(_ context.Context, msgs []llm.Msg, _ []llm.Tool, _ float64, _, _ int, _ llm.Extra) (llm.ChatReply, error) {
	g.forced++
	last := msgs[len(msgs)-1].Content
	i := strings.Index(last, "<fast_decisions>\n")
	id := 0
	if i >= 0 {
		fmt.Sscanf(last[i+len("<fast_decisions>\n"):], "%d.", &id)
	}
	return call("decision", map[string]any{"id": id}), nil
}

func (g *greedy) CallPrefix(context.Context, []llm.Tool, string, string) (string, string, error) {
	return "P", "S", nil
}

// The loop from a live session: a forced call that fails is not offered,
// nor forced, again in the turn.
func TestFailedOfferNotRepeated(t *testing.T) {
	db, err := cache.Open(filepath.Join(t.TempDir(), "library.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	args := map[string]any{"command": "python3 -m py_compile nothere.py", "description": "compile"}
	c, _ := cache.Generalize("bash", args, "/work")
	db.Observe(context.Background(), c, args, 0)
	db.Observe(context.Background(), c, args, 0) // routine: may be forced
	g := &greedy{steps: steps{replies: []llm.ChatReply{{Text: "there is no such file"}}}}
	a := New(Config{D: firstD1{}, LLM: g, W: open(t), Cache: db, Learn: true, Force: 0.8})
	if _, err := a.Turn(context.Background(), "compile nothere.py"); err != nil {
		t.Fatal(err)
	}
	if g.forced != 1 || len(g.seen) != 1 {
		t.Fatalf("forced %d times, %d free steps", g.forced, len(g.seen))
	}
	if strings.Contains(g.seen[0][len(g.seen[0])-1].Content, "<fast_decisions>") {
		t.Fatal("the failed call was offered again")
	}
}

// A question about the code must not be answered by changing it or by
// running the suite; an edit or a run of the tests is offered only when the
// request asks for work, or right after a change.
func TestWantedByRequest(t *testing.T) {
	edit := cache.Suggestion{Tool: "edit", Template: cache.Template{Tool: "edit", Family: "edit .py"}}
	pytest := cache.Suggestion{Tool: "bash", Template: cache.Template{Tool: "bash", Family: "python -m pytest"}}
	status := cache.Suggestion{Tool: "bash", Template: cache.Template{Tool: "bash", Family: "git status"}}
	read := cache.Suggestion{Tool: "bash", Template: cache.Template{Tool: "bash", Family: "cat"}}
	kept := func(st cache.State, p policy, s cache.Suggestion) bool {
		out := wantedByRequest(st, p, []cache.Suggestion{s})
		return len(out) == 1
	}
	question := cache.State{Request: "How many tests are there?"}
	for _, s := range []cache.Suggestion{edit, pytest} {
		if kept(question, policyInspect, s) {
			t.Errorf("%s offered for a question", s.Tool)
		}
	}
	if !kept(question, policyInspect, status) || !kept(question, policyInspect, read) {
		t.Error("a cheap read-only offer was dropped for a question")
	}
	if !kept(cache.State{Request: "Run the tests."}, policyRun, pytest) {
		t.Error("tests not offered when asked to run them")
	}
	if !kept(cache.State{Request: "Fix the failing test."}, policyChange, edit) {
		t.Error("edit not offered when asked to fix")
	}
	afterEdit := cache.State{Request: "And now?", Steps: []cache.Step{{Tool: "edit"}}}
	if !kept(afterEdit, policyChange, pytest) || !kept(afterEdit, policyChange, edit) {
		t.Error("the natural next step after an edit was dropped")
	}
	if kept(cache.State{Request: "Hello!"}, policyAnswer, status) {
		t.Error("an offer was kept for a chat turn")
	}
}

func TestCodePolicy(t *testing.T) {
	for _, c := range []struct {
		req string
		p   policy
	}{
		{"Hello!", policyAnswer},
		{"What does your system prompt say?", policyAnswer},
		{"What is the difference between a list and a tuple?", policyAnswer},
		{"How many tests are there?", policyInspect},
		{"Explain what count_items does.", policyInspect},
		{"What is MAX_ITEMS?", policyInspect},
		{"Run the tests.", policyRun},
		{"Run the tests and tell me which test fails.", policyInspect},
		{"Fix the failing test.", policyChange},
		{"Change MAX_ITEMS to 300.", policyChange},
		{"Now make MAX_ITEMS 100.", policyChange},
		{"Enhance the application.", policyChange},
	} {
		if got, sure := codePolicy(c.req); got != c.p || !sure {
			t.Errorf("%q: %v (sure %v), want %v", c.req, got, sure, c.p)
		}
	}
}

// A request for information is read-only; a request for work is not.
func TestReadOnlyRequest(t *testing.T) {
	for _, c := range []struct {
		req string
		ro  bool
	}{
		{"Run the tests and tell me which test fails.", true},
		{"How many tests are there?", true},
		{"What is MAX_ITEMS?", true},
		{"Explain what count_items does.", true},
		{"Which test fails?", true},
		{"List the files.", true},
		{"Show me the diff.", true},
		{"Can you check it's AST?", true},
		{"Fix the failing test.", false},
		{"Change MAX_ITEMS to 300.", false},
		{"Now make MAX_ITEMS 100.", false},
		{"Do the TODO in parse_file.", false},
		{"Enhance the application.", false},
		{"Continue.", false},
		{"Run the tests again.", true},
	} {
		if got := readOnlyRequest(c.req); got != c.ro {
			t.Errorf("%q: read-only %v, want %v", c.req, got, c.ro)
		}
	}
}

// The model is not allowed to fix what it was only asked to report.
func TestReadOnlyBlocksEdit(t *testing.T) {
	w := open(t)
	l := &steps{replies: []llm.ChatReply{
		call("write", map[string]any{"filePath": "notes.txt", "content": "x"}),
	}}
	a := New(Config{LLM: l, W: w})
	reply, err := a.Turn(context.Background(), "What files are there?")
	if err != nil || reply == "" {
		t.Fatal(reply, err)
	}
	if _, err := w.ReadFile("notes.txt"); err == nil {
		t.Fatal("a read-only request wrote a file")
	}
	if !strings.Contains(reply, "did not edit any files") {
		t.Fatalf("the blocked edit was not reported: %q", reply)
	}
}

// A request to create is not read-only.
func TestChangeAllowsWrite(t *testing.T) {
	w := open(t)
	l := &steps{replies: []llm.ChatReply{
		call("write", map[string]any{"filePath": "notes.txt", "content": "x"}),
		{Text: "Wrote notes.txt."},
	}}
	a := New(Config{LLM: l, W: w})
	if _, err := a.Turn(context.Background(), "Create notes.txt with x."); err != nil {
		t.Fatal(err)
	}
	b, err := w.ReadFile("notes.txt")
	if err != nil || string(b) != "x" {
		t.Fatalf("write did not run: %q %v", b, err)
	}
}

// A turn that gets stuck must not teach the library its own loop.
func TestStuckTurnUnlearns(t *testing.T) {
	db, err := cache.Open(filepath.Join(t.TempDir(), "library.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	l := &steps{}
	for i := 0; i < 6; i++ {
		l.replies = append(l.replies, call("bash", map[string]any{"command": testCommand, "description": "compile"}))
	}
	a := New(Config{D: firstD1{}, LLM: l, W: open(t), Cache: db, Learn: true})
	reply, err := a.Turn(context.Background(), "compile the project")
	if err != nil || !strings.HasPrefix(reply, "I stopped:") {
		t.Fatalf("reply %q, %v", reply, err)
	}
	if own, _ := db.Count(context.Background()); own != 0 {
		t.Fatalf("%d templates learned from a stuck turn", own)
	}
}

// --steps -1 removes the turn's step cap; the loop still ends on a reply.
func TestNoStepLimit(t *testing.T) {
	l := &steps{}
	for i := 0; i < 15; i++ {
		l.replies = append(l.replies, call("bash", map[string]any{"command": fmt.Sprintf("echo %d", i), "description": "step"}))
	}
	a := New(Config{LLM: l, W: open(t), Steps: -1})
	reply, err := a.Turn(context.Background(), "Do the TODO")
	if err != nil || reply != "done" || len(l.seen) != 16 {
		t.Fatalf("reply %q, %d LLM calls, %v", reply, len(l.seen), err)
	}
}

func TestNamesWhatRequestNames(t *testing.T) {
	offer := func(cmd string) map[int]cache.Suggestion {
		return map[int]cache.Suggestion{1: {Tool: "bash", Args: map[string]any{"command": cmd}, P: 0.9}}
	}
	for _, c := range []struct {
		req, cmd string
		ok       bool
	}{
		{"ls -la /", "ls -la", false},
		{"list the folders in the root /", "ls -la", false},
		{"list the folders in the root /", "ls -la /", true},
		{"run the tests", "python -m unittest discover -s tests -v", true},
		{"set MAX_ITEMS in src/inventory/store.py to 200", "rg -n MAX_ITEMS", true},
		{"show me src/inventory/parser.py", "cat src/inventory/store.py", false},
		{"what does go.mod require?", "cat go.mod", true},
	} {
		if got := namesWhatRequestNames(c.req, offer(c.cmd)); got != c.ok {
			t.Errorf("%q / %q: %v", c.req, c.cmd, got)
		}
	}
}

func TestRecoverCall(t *testing.T) {
	// the shape seen live: prose, a fence, the command, then the markup's tail
	text := "Let me fix the path.\n\n**Step 1: Create the file**\n\n```bash\ncat > app.py << 'EOF'\nprint(\"hi\")\nEOF\n\n</parameter>\n<parameter=description>\nWrite app.py\n</parameter>\n</function>\n</tool_call>"
	c, ok := recoverCall(text)
	if !ok || c.Name != "bash" {
		t.Fatalf("not recovered: %+v %v", c, ok)
	}
	var a map[string]string
	json.Unmarshal([]byte(c.Args), &a)
	if a["command"] != "cat > app.py << 'EOF'\nprint(\"hi\")\nEOF" || a["description"] != "Write app.py" {
		t.Fatalf("args %q", a)
	}
	// a whole call in markup that the server did not parse
	c, ok = recoverCall("<tool_call>\n<function=read>\n<parameter=filePath>\nsrc/a.py\n</parameter>\n</function>\n</tool_call>")
	if !ok || c.Name != "read" || c.Args != `{"filePath":"src/a.py"}` {
		t.Fatalf("markup call: %+v %v", c, ok)
	}
	// prose with a code block and no markup is a reply
	if _, ok := recoverCall("Run this:\n```bash\nls\n```\n"); ok {
		t.Fatal("a plain reply was taken for a call")
	}
}

// The LLM repeating a call that gets nowhere is stopped, not left to burn
// the step budget.
func TestStuckLoopStops(t *testing.T) {
	var rs []llm.ChatReply
	for i := 0; i < 10; i++ {
		rs = append(rs, call("bash", map[string]any{"command": "ls nothere", "description": "list"}))
	}
	l := &steps{replies: rs}
	a := New(Config{D: firstD1{}, LLM: l, W: open(t)})
	reply, err := a.Turn(context.Background(), "what is in nothere?")
	if err != nil || !strings.HasPrefix(reply, "I stopped: I ran the same command 4 times") || len(l.seen) != 4 {
		t.Fatalf("%d steps, reply %q, %v", len(l.seen), reply, err)
	}
}
