package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/xen0bit/dbox/internal/decide"
	"github.com/xen0bit/dbox/internal/lib"
	"github.com/xen0bit/dbox/internal/llm"
	"github.com/xen0bit/dbox/internal/sandbox"
)

// fakeD1 answers by word overlap with the request: a choice picks the option
// sharing the most words, a noul says yes unless no(question, request), a
// span copies the last number in the request.
type fakeD1 struct {
	no func(question, request string) bool
}

var numRe = regexp.MustCompile(`[0-9]+`)

func words(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	})
}

func (f fakeD1) Ask(_ context.Context, state any, qs map[string]any) (*decide.Answers, error) {
	st := state.(map[string]any)
	req, _ := st["request"].(string)
	lreq := strings.ToLower(req)
	out := map[string]any{}
	for id, q := range qs {
		m := q.(map[string]any)
		text, _ := m["instructions"].(string)
		switch m["type"] {
		case "choice":
			ps := map[string]any{}
			best, bs := "", -1
			for k := range m["criteria"].(map[string]any) {
				ps[k] = 0.0
				s := 0
				for _, w := range words(k) {
					if len(w) > 2 && strings.Contains(lreq, w) {
						s++
					}
				}
				if s > bs || s == bs && k < best {
					best, bs = k, s
				}
			}
			ps[best] = 0.9
			out[id] = map[string]any{"type": "choice", "probabilities": ps}
		case "noul":
			p := 0.9
			if f.no != nil && f.no(text, req) {
				p = 0.05
			}
			out[id] = map[string]any{"type": "noul", "noul": p}
		case "text":
			ns := numRe.FindAllString(req, -1)
			v := ""
			if len(ns) > 0 {
				v = ns[len(ns)-1]
			}
			out[id] = map[string]any{"type": "text", "text": v, "span_prob": 0.8, "found": 0.9}
		}
	}
	return &decide.Answers{Raw: out}, nil
}

// script is an LLM: loop turns come from loop (by request), authoring
// answers from json (by system prompt).
type script struct {
	verify func(user string) string // answers checks; nil: "VERDICT: correct"
	hints  []string                 // loop requests that carried a note
	loop   map[string][]llm.ChatReply
	json   func(system, user string) string
	calls  int
	pos    map[string]int
}

func (s *script) Chat(_ context.Context, msgs []llm.Msg, _ []llm.Tool, _ float64, _, _ int) (llm.ChatReply, error) {
	s.calls++
	if strings.HasPrefix(msgs[0].Content, "A fast assistant") {
		if s.verify == nil {
			return llm.ChatReply{Text: "VERDICT: correct"}, nil
		}
		return llm.ChatReply{Text: s.verify(msgs[1].Content)}, nil
	}
	var task string
	for _, m := range msgs {
		if m.Role == "user" {
			task = m.Content // the last user message is the request
		}
	}
	if strings.Contains(task, "(Note: ") {
		s.hints = append(s.hints, task)
	}
	for k, rs := range s.loop {
		if strings.Contains(task, k) {
			i := s.pos[k]
			s.pos[k]++
			if i < len(rs) {
				return rs[i], nil
			}
		}
	}
	return llm.ChatReply{Text: "(unscripted)"}, nil
}

func (s *script) ChatJSON(_ context.Context, msgs []llm.Msg, _ map[string]any, _ float64, _, _ int) (llm.ChatReply, error) {
	s.calls++
	return llm.ChatReply{Text: s.json(msgs[0].Content, msgs[len(msgs)-1].Content)}, nil
}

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
	w, err := sandbox.Open(context.Background(), sandbox.Config{Wasm: wasm, HostDir: dir, CacheDir: filepath.Join(os.TempDir(), "dbox-test-wazero")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	return w
}

const lookupSpec = `{"name": "config-lookup",
 "examples": ["What is the pool_size in staging?", "What is the ttl_s in prod?", "What is the pool_size in prod?"],
 "near_misses": ["Set pool_size in staging to 10", "Set ttl_s in prod to 5"],
 "entry": [{"question": "Does the request ask for the value of a setting without changing it?", "yes": "it asks what a setting is", "no": "it asks to change a setting"}],
 "nodes": [
  {"id": "env", "kind": "choice", "text": "Which config file is for the environment the request names?", "options": {"command": "ls config/*.ini"}, "present": "Is one of the options the config file for the environment the request names?", "yes": "an option is that file", "no": "no option is that file"},
  {"id": "file", "kind": "read", "text": "{env}"},
  {"id": "line", "kind": "choice", "text": "Which line sets the setting the request asks about?", "options": {"lines_of": "file"}, "present": "Does one of the options set the setting the request asks about?", "yes": "a line sets it", "no": "no line sets it"},
  {"id": "answer", "kind": "reply", "text": "{line|key} is {line|value} in {env}."}]}`

const changeSpec = `{"name": "config-change",
 "examples": ["Set ttl_s in staging to 600", "Set pool_size in prod to 80", "Set ttl_s in prod to 120"],
 "near_misses": ["What is the ttl_s in staging?", "What is the pool_size in prod?"],
 "entry": [{"question": "Does the request ask to change a setting?", "yes": "it asks to set a setting to a new value", "no": "it asks what a setting is"}],
 "nodes": [
  {"id": "env", "kind": "choice", "text": "Which config file is for the environment the request names?", "options": {"command": "ls config/*.ini"}, "present": "Is one of the options the config file for the environment the request names?", "yes": "an option is that file", "no": "no option is that file"},
  {"id": "file", "kind": "read", "text": "{env}"},
  {"id": "line", "kind": "choice", "text": "Which line sets the setting the request wants changed?", "options": {"lines_of": "file"}, "present": "Does one of the options set the setting the request wants changed?", "yes": "a line sets it", "no": "no line sets it"},
  {"id": "value", "kind": "span", "text": "The new value the request asks for"},
  {"id": "edit", "kind": "write", "path": "{env}", "old": "{line|line}", "new": "{line|key} = {value}"},
  {"id": "done", "kind": "reply", "text": "Set {line|key} to {value} in {env}."}]}`

func TestLearnThenServe(t *testing.T) {
	ctx := context.Background()
	w := open(t)
	llmS := &script{pos: map[string]int{}, loop: map[string][]llm.ChatReply{
		"pool_size in staging": {call("run", map[string]any{"command": "cat config/staging.ini"}), {Text: "pool_size is 20 in staging."}},
		"ttl_s in staging to 600": {call("write", map[string]any{"path": "config/staging.ini", "old": "ttl_s = 300", "new": "ttl_s = 600"}),
			{Text: "Set ttl_s to 600 in staging."}},
	}, json: func(system, user string) string {
		switch {
		case strings.HasPrefix(system, "You write procedures"):
			if strings.Contains(user, "to 600") {
				return changeSpec
			}
			return lookupSpec
		case strings.HasPrefix(system, "You check the work"):
			return `{"verdicts": [{"n": 1, "ok": true, "reason": "right"}, {"n": 2, "ok": true, "reason": "right"}]}`
		}
		t.Fatalf("unexpected JSON call: %s", system[:40])
		return ""
	}}
	// the lookup's gate says no to change requests, the change's to lookups
	d := fakeD1{no: func(q, req string) bool {
		change := strings.HasPrefix(req, "Set ")
		return strings.Contains(q, "without changing it") && change || strings.Contains(q, "ask to change a setting") && !change
	}}
	a := New(Config{D: d, LLM: llmS, W: w, Library: t.TempDir(), Learn: true})

	// 1. empty library: the LLM does it, and the library learns a lookup
	reply, err := a.Turn(ctx, "What is the pool_size in staging?")
	if err != nil {
		t.Fatal(err)
	}
	if reply != "pool_size is 20 in staging." {
		t.Fatalf("turn 1 reply %q", reply)
	}
	procs, _ := lib.Load(a.Library)
	if len(procs) != 1 || procs[0].Name != "config-lookup" {
		t.Fatalf("library after turn 1: %v", names(procs))
	}

	// 2. a variant: d1 serves it with no LLM call
	before := llmS.calls
	reply, err = a.Turn(ctx, "What is the ttl_s in prod?")
	if err != nil {
		t.Fatal(err)
	}
	if reply != "ttl_s is 900 in config/prod.ini." || llmS.calls != before {
		t.Fatalf("turn 2: reply %q, llm calls %d", reply, llmS.calls-before)
	}

	// 3. a change: the lookup's gate turns it away; the LLM edits; the
	// library learns a change procedure, replayed on the project as it was,
	// and the LLM's edit is what is left in the project
	reply, err = a.Turn(ctx, "Set ttl_s in staging to 600")
	if err != nil {
		t.Fatal(err)
	}
	procs, _ = lib.Load(a.Library)
	if len(procs) != 2 {
		t.Fatalf("library after turn 3: %v", names(procs))
	}
	staging, _ := w.ReadFile("config/staging.ini")
	prod, _ := w.ReadFile("config/prod.ini")
	if !strings.Contains(string(staging), "ttl_s = 600") || !strings.Contains(string(prod), "pool_size = 50\n") || !strings.Contains(string(prod), "ttl_s = 900") {
		t.Fatalf("project after turn 3 (replays must leave no trace):\nstaging:\n%s\nprod:\n%s", staging, prod)
	}
	if got := w.ChangedSince(sandbox.Snapshot{}); len(got) != 1 || got[0] != "config/staging.ini" {
		t.Fatalf("changed files after turn 3: %v", got)
	}
	r, err := w.Exec(ctx, "cat /work/config/prod.ini", sandbox.ExecOptions{})
	if err != nil || strings.Contains(r.Stdout, "80") || strings.Contains(r.Stdout, "120") {
		t.Fatalf("guest prod.ini after replays: %q %v", r.Stdout, err)
	}

	// 4. another change: d1 does it alone
	before = llmS.calls
	reply, err = a.Turn(ctx, "Set pool_size in prod to 75")
	if err != nil {
		t.Fatal(err)
	}
	prod, _ = w.ReadFile("config/prod.ini")
	if llmS.calls != before || !strings.Contains(string(prod), "pool_size = 75") {
		t.Fatalf("turn 4: reply %q, llm calls %d, prod:\n%s", reply, llmS.calls-before, prod)
	}
}

func names(ps []*lib.Procedure) []string {
	var out []string
	for _, p := range ps {
		out = append(out, p.Name+"@"+p.Version)
	}
	return out
}

// A procedure that fails replay goes back to the author with where it
// stopped; the corrected one is kept, and a run that fails every attempt
// is recorded in the budget.
func TestAuthorFeedback(t *testing.T) {
	ctx := context.Background()
	w := open(t)
	bad := strings.Replace(lookupSpec, `"command": "ls config/*.ini"`, `"command": "ls conf/*.ini"`, 1)
	var feedback []string
	n := 0
	llmS := &script{pos: map[string]int{}, loop: map[string][]llm.ChatReply{
		"pool_size in staging": {call("run", map[string]any{"command": "cat config/staging.ini"}), {Text: "pool_size is 20 in staging."}},
	}, json: func(system, user string) string {
		switch {
		case strings.HasPrefix(system, "You write procedures"):
			n++
			if n > 1 {
				feedback = append(feedback, user)
			}
			if n == 1 {
				return bad
			}
			return lookupSpec
		case strings.HasPrefix(system, "You check the work"):
			return `{"verdicts": [{"n": 1, "ok": true, "reason": "right"}, {"n": 2, "ok": true, "reason": "right"}]}`
		}
		return "{}"
	}}
	d := fakeD1{no: func(q, req string) bool {
		return strings.HasPrefix(req, "Set ") && strings.Contains(q, "without changing it")
	}}
	a := New(Config{D: d, LLM: llmS, W: w, Library: t.TempDir(), Learn: true})
	if _, err := a.Turn(ctx, "What is the pool_size in staging?"); err != nil {
		t.Fatal(err)
	}
	procs, _ := lib.Load(a.Library)
	if n != 2 || len(procs) != 1 || len(feedback) != 1 {
		t.Fatalf("author calls %d, library %v, feedback %q", n, names(procs), feedback)
	}
	if !strings.Contains(feedback[0], `stopped at node "env"`) {
		t.Fatalf("feedback does not name the bad node: %s", feedback[0])
	}
	t.Log(feedback[0][strings.LastIndex(feedback[0], "Fix these"):])
	if procs[0].Author != "llm attempt 2" {
		t.Fatalf("author %q", procs[0].Author)
	}

	// every attempt bad: nothing saved, the budget remembers the kind
	n = -100
	llmS.loop["ttl_s in prod"] = []llm.ChatReply{call("run", map[string]any{"command": "cat config/prod.ini"}), {Text: "ttl_s is 900 in prod."}}
	os.RemoveAll(a.Library)
	os.MkdirAll(a.Library, 0o755)
	llmS.json = func(system, user string) string {
		if strings.HasPrefix(system, "You write procedures") {
			return bad
		}
		return `{"verdicts": []}`
	}
	if _, err := a.Turn(ctx, "What is the ttl_s in prod?"); err != nil {
		t.Fatal(err)
	}
	procs, _ = lib.Load(a.Library)
	b := a.budget()
	// the failure is in the budget; the request is recorded anyway
	if len(procs) != 1 || procs[0].Author != "recorded" || len(b.Entries) != 1 || b.Entries[0].Fails != 1 {
		t.Fatalf("after failed authoring: library %v, budget %+v", names(procs), b.Entries)
	}
}

func TestNearMisses(t *testing.T) {
	var s spec
	if err := json.Unmarshal([]byte(lookupSpec), &s); err != nil {
		t.Fatal(err)
	}
	p, errs := s.toProcedure()
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	loose := New(Config{D: fakeD1{}})
	fb, err := loose.checkNearMisses(context.Background(), p)
	if err != nil || !strings.Contains(fb, `"Set pool_size in staging to 10"`) {
		t.Fatalf("a gate that lets near misses through: %q %v", fb, err)
	}
	tight := New(Config{D: fakeD1{no: func(q, req string) bool { return strings.HasPrefix(req, "Set ") }}})
	if fb, err := tight.checkNearMisses(context.Background(), p); err != nil || fb != "" {
		t.Fatalf("a gate that turns them away: %q %v", fb, err)
	}
}

func saveSpec(t *testing.T, dir, js string) {
	t.Helper()
	var sp spec
	if err := json.Unmarshal([]byte(js), &sp); err != nil {
		t.Fatal(err)
	}
	p, errs := sp.toProcedure()
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	p.Author = "llm attempt 1"
	if err := lib.Save(dir, p); err != nil {
		t.Fatal(err)
	}
}

func procByName(t *testing.T, dir, name string) *lib.Procedure {
	t.Helper()
	ps, _ := lib.Load(dir)
	for _, p := range ps {
		if p.Name == name {
			return p
		}
	}
	t.Fatalf("no procedure %s in %v", name, names(ps))
	return nil
}

// Trust: results are checked until Trust of them were right; then d1
// serves alone. A wrong result is undone, the LLM does the request with
// the check's finding, and the procedure is repaired.
func TestTrustAndRepair(t *testing.T) {
	ctx := context.Background()
	w := open(t)
	dir := t.TempDir()
	saveSpec(t, dir, lookupSpec)
	saveSpec(t, dir, changeSpec)
	d := fakeD1{no: func(q, req string) bool {
		change := strings.HasPrefix(req, "Set ")
		return strings.Contains(q, "without changing it") && change || strings.Contains(q, "ask to change a setting") && !change
	}}
	llmS := &script{pos: map[string]int{}, loop: map[string][]llm.ChatReply{
		"ttl_s in staging to 600": {call("write", map[string]any{"path": "config/staging.ini", "old": "ttl_s = 300", "new": "ttl_s = 600"}), {Text: "Set ttl_s to 600."}},
	}, json: func(system, user string) string {
		switch {
		case strings.HasPrefix(system, "A procedure for a small decision model"):
			return `{"same_kind": true, "reason": "same"}`
		case strings.HasPrefix(system, "You write procedures"):
			return changeSpec
		case strings.HasPrefix(system, "You check the work"):
			return `{"verdicts": [{"n": 1, "ok": true, "reason": "right"}, {"n": 2, "ok": true, "reason": "right"}]}`
		}
		return "{}"
	}}
	a := New(Config{D: d, LLM: llmS, W: w, Library: dir, Learn: true, Trust: 2})

	for i, req := range []string{"What is the ttl_s in prod?", "What is the pool_size in prod?"} {
		before := llmS.calls
		reply, err := a.Turn(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if llmS.calls != before+1 || !strings.Contains(reply, "config/prod.ini") {
			t.Fatalf("check %d: reply %q, llm calls %d (want 1: the check)", i+1, reply, llmS.calls-before)
		}
	}
	if p := procByName(t, dir, "config-lookup"); p.Stats.Checked != 2 {
		t.Fatalf("checked %d, want 2", p.Stats.Checked)
	}
	before := llmS.calls
	if _, err := a.Turn(ctx, "What is the pool_size in staging?"); err != nil || llmS.calls != before {
		t.Fatalf("a trusted procedure was checked again (llm calls %d) %v", llmS.calls-before, err)
	}

	// the change procedure's result is checked and found wrong
	llmS.verify = func(string) string { return "VERDICT: wrong: the cache section also needs a comment" }
	reply, err := a.Turn(ctx, "Set ttl_s in staging to 600")
	if err != nil {
		t.Fatal(err)
	}
	if reply != "Set ttl_s to 600." {
		t.Fatalf("the LLM did not take over: %q", reply)
	}
	if len(llmS.hints) == 0 || !strings.Contains(llmS.hints[0], "the cache section also needs a comment") {
		t.Fatalf("the LLM did not get the check's finding: %q", llmS.hints)
	}
	p := procByName(t, dir, "config-change")
	if p.Version != "v02" || p.Stats.Checked != 0 || p.Stats.Wrong != 1 {
		t.Fatalf("after a wrong result: %s checked %d wrong %d (want v02, 0, 1)", p.Version, p.Stats.Checked, p.Stats.Wrong)
	}
	staging, _ := w.ReadFile("config/staging.ini")
	if !strings.Contains(string(staging), "ttl_s = 600") || len(w.ChangedSince(sandbox.Snapshot{})) != 1 {
		t.Fatalf("project after the repaired turn:\n%s", staging)
	}
}

func TestParseVerdict(t *testing.T) {
	for in, want := range map[string]verdict{
		"VERDICT: correct": {verdict: "correct"},
		"**VERDICT: wrong: app/__init__.py also has the version**": {verdict: "wrong", reason: "app/__init__.py also has the version"},
		"Looks fine.\nVERDICT: Correct.":                           {verdict: "correct"},
		"I think so":                                               {},
	} {
		if got := parseVerdict(in); got != want {
			t.Errorf("parseVerdict(%q) = %+v, want %+v", in, got, want)
		}
	}
}

// cutOffLLM fails its first call the way llama-server does when a tool
// call runs past the reply limit, then answers.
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

func (c *cutOffLLM) ChatJSON(ctx context.Context, msgs []llm.Msg, schema map[string]any, temperature float64, seed, maxTokens int) (llm.ChatReply, error) {
	return llm.ChatReply{Text: "{}"}, nil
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
			Args: `{"path": "app.py", "old": "", "new": "import json\ndef main():\n    print(\"hi\")\ndef unfinish`}}}, nil
	}
	return llm.ChatReply{Text: "done"}, nil
}

func (c *cutWriteLLM) ChatJSON(ctx context.Context, msgs []llm.Msg, schema map[string]any, temperature float64, seed, maxTokens int) (llm.ChatReply, error) {
	return llm.ChatReply{Text: "{}"}, nil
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
		`{"path": "a.py", "new": "x\ny`:  "x\ny",
		`{"path": "a.py", "new": "x\\`:   "x\\",
		`{"path": "a.py", "new": "x\`:    "x",
		`{"path": "a.py", "new": "x\u00`: "x",
		`{"path": "a.py", "new": "x"}`:   "x",
	} {
		m := partialArgs(in)
		if m["path"] != "a.py" || m["new"] != want {
			t.Errorf("partialArgs(%q) = %q", in, m)
		}
	}
}

// Recall: when the LLM cannot write a procedure, the turn is recorded, and
// the same request, reworded, is then served by d1 alone.
func TestRecordWhenAuthoringFails(t *testing.T) {
	ctx := context.Background()
	w := open(t)
	cmd := `python3 -c "print([0, 1, 1, 2, 3, 5, 8])"`
	llmS := &script{pos: map[string]int{}, loop: map[string][]llm.ChatReply{
		"fibonacci": {
			call("run", map[string]any{"command": `python3 -c "import math; print(math.fibonacci(3))"`}), // fails
			call("run", map[string]any{"command": cmd}),
			{Text: "Here it is:\n\n[0, 1, 1, 2, 3, 5, 8]\n\nComputed with a loop in {python}."},
		},
	}, json: func(system, user string) string {
		return `{"name": "x", "nodes": []}` // the LLM cannot write procedures
	}}
	d := fakeD1{no: func(q, req string) bool {
		// the recorded gate lets in rewordings of the request, nothing else
		return strings.Contains(q, "exactly what this earlier request asked") && !strings.Contains(strings.ToLower(req), "fibonacci")
	}}
	lib0 := t.TempDir()
	a := New(Config{D: d, LLM: llmS, W: w, Library: lib0, Learn: true})
	if _, err := a.Turn(ctx, "Can you run python to generate the fibonacci sequence?"); err != nil {
		t.Fatal(err)
	}
	ps, _ := lib.Load(lib0)
	var p *lib.Procedure
	for _, q := range ps {
		if q.Author == "recorded" {
			p = q
		}
	}
	if p == nil {
		t.Fatalf("nothing recorded: %v", names(ps))
	}
	if len(p.Nodes) != 2 || p.Nodes[0].Run != cmd || p.Nodes[1].Reply != "Here it is:\n\n{dbox_out_1}\n\nComputed with a loop in {python}." {
		t.Fatalf("recorded %+v", p.Nodes)
	}
	before := llmS.calls
	reply, err := a.Turn(ctx, "Generate the fibonacci sequence with python")
	if err != nil {
		t.Fatal(err)
	}
	if llmS.calls != before || !strings.Contains(reply, "[0, 1, 1, 2, 3, 5, 8]") || !strings.Contains(reply, "{python}") {
		t.Fatalf("not served by d1: %d LLM calls, reply %q", llmS.calls-before, reply)
	}
}
