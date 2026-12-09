package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/xen0bit/dbox/internal/cache"
	"github.com/xen0bit/dbox/internal/llm"
	"github.com/xen0bit/dbox/internal/trace"
)

// d1 as a tool-call cache: before each LLM step, the calls the library
// says are likely next are offered in a <fast_decisions> block appended to
// the newest message (the request, or the last tool result), so nothing
// the LLM has already seen changes and the prompt cache holds. The LLM
// takes one with the decision tool, as offered or with a small change.
// Every call made is added to the project's library.

var decisionTool = llm.Tool{Name: "decision",
	Description: "Make one of the tool calls offered in the latest <fast_decisions> block, by its number: as offered, or with oldString in it replaced by newString (a small change, such as another file name or value). " +
		"For an offered edit, the change applies to its new text. Use it instead of writing the same call yourself.",
	Params: obj(map[string]any{
		"id":        map[string]any{"type": "integer", "description": "The number of the offered call; 0 when none of them fits"},
		"oldString": str("Optional: text in the offered call to replace"),
		"newString": str("Optional: its replacement"),
	}, "id")}

const fastSystem = ` A fast model may offer likely next tool calls in a <fast_decisions> block after the request or a tool result. When one is the call you would make next, use decision with its number instead of writing the call; to adjust it slightly, add oldString and newString. Ignore them when none fits.`

// fastState is a turn's side of the cache.
// learnedCall is a call this turn added to the project library, so a turn
// that ends stuck can take it back.
type learnedCall struct {
	template int64
	args     map[string]any
	prev     int64
}

type fastState struct {
	learned []learnedCall            // calls observed this turn, for a rollback
	offered map[int]cache.Suggestion // the latest block, by number
	shown   map[int]cache.Suggestion // every offer of this turn (numbers are unique)
	topP    float64                  // d1's relevance for the first offer
	made    map[string]int           // every call of this turn (as offered) → its step
	failed  map[string]bool          // calls of this turn that failed
	changed int                      // the step of the turn's last edit or write (-1: none)
	n       int                      // calls made this turn
	lastBad bool                     // the last call failed
	forcing bool                     // a forced decision is running: not learned from
	passed  map[string]int           // offers of this turn the LLM passed over, by how often
	steps   []cache.Step
	prev    int64 // the last call's template in the project library
	firstOK bool  // the request's first call is recorded
}

// showMin is the relevance an offer needs to be shown.
const showMin = 0.3

// track notes every call of the turn, failed or not: a failed call is not
// offered again in the turn, a made one only after a file changed.
func (a *Agent) track(t *turn, tool, argsJSON string, code int, out string) {
	f := &t.fast
	var args map[string]any
	if json.Unmarshal([]byte(argsJSON), &args) != nil {
		return
	}
	shown := ""
	if c, ok := cache.Generalize(tool, args, "/work"); ok {
		sargs := cache.ArgsOf(c.Tool, c.Shape, c.Values)
		if c.Tool == "edit" {
			sargs = map[string]any{"filePath": c.Values[0], "oldString": args["oldString"], "newString": args["newString"]}
		}
		if sargs != nil {
			shown = cache.Show(c.Tool, sargs)
		}
	}
	if f.made == nil {
		f.made, f.failed, f.changed = map[string]int{}, map[string]bool{}, -1
	}
	if shown != "" && tool == "bash" {
		if a.lastOut == nil {
			a.lastOut, a.same = map[string]string{}, map[string]bool{}
		}
		if prev, ok := a.lastOut[shown]; ok && prev == out {
			a.same[shown] = true
		} else {
			delete(a.same, shown) // the project changed: a new output is news
		}
		a.lastOut[shown] = out
	}
	if shown != "" {
		f.made[shown] = f.n
		if code != 0 {
			f.failed[shown] = true
		}
	}
	if code == 0 && (tool == "edit" || tool == "write") {
		f.changed = f.n
	}
	f.lastBad = code != 0
	f.n++
}

// suggest computes the block to offer before the next LLM step ("" none).
func (a *Agent) suggest(ctx context.Context, t *turn) string {
	if a.Cache == nil || a.D == nil || t.policy == policyAnswer {
		return ""
	}
	f := &t.fast
	f.offered = nil
	dl := a.Deadline
	if dl == 0 {
		dl = 400 * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(ctx, dl)
	defer cancel()
	start := time.Now()
	st := cache.State{Request: t.task, Dir: "/work", Steps: f.steps}
	cs, err := a.Cache.Candidates(ctx, st, a.Suggest)
	if err != nil {
		a.cacheNote("candidates", err)
		return ""
	}
	sugs, err := a.Cache.Concrete(ctx, st, cs, a.Suggest)
	if err != nil {
		a.cacheNote("concrete", err)
		return ""
	}
	// earlier commands the moment names (an id, a file), wherever they sit
	// in the graph
	if rec, err := a.Cache.Recall(ctx, st, 8); err != nil {
		a.cacheNote("recall", err)
	} else {
		sugs = cache.Merge(rec, sugs, 24)
	}
	// earlier edits that apply to the files as they are now
	edits, err := a.Cache.Edits(ctx, st, a.W.ReadFile, 4)
	if err != nil {
		a.cacheNote("edits", err)
	}
	// a value edit of the file just read: the line, with the new text left
	// for the LLM to change
	if t.policy == policyChange {
		spans, err := a.Cache.Spans(ctx, a.d1("cache:span"), st, a.W.ReadFile, 1)
		if err != nil {
			a.cacheNote("span", err)
		}
		edits = append(edits, spans...)
	}
	// a call already made this turn is not offered again, unless a file
	// changed since (tests rerun after an edit)
	// (a failed call is not offered again this turn at all)
	fresh := func(s cache.Suggestion) bool {
		if !cache.Cacheable(s.Tool, s.Args) {
			return false
		}
		if f.passed[s.Shown] >= 3 {
			return false // offered three times this turn and never taken
		}
		if a.same[s.Shown] {
			return false // gave the same output twice this session
		}
		if f.failed[s.Shown] {
			return false
		}
		i, made := f.made[s.Shown]
		return !made || (f.n > 0 && f.changed > i)
	}
	// command templates the LLM keeps passing over are not offered any more
	var keep []cache.Suggestion
	for _, s := range edits {
		if fresh(s) {
			keep = append(keep, s)
		}
	}
	for _, s := range sugs {
		if !fresh(s) {
			continue
		}
		shown, taken := a.Cache.Fate(ctx, s.Template)
		if shown >= 8 && taken == 0 {
			continue
		}
		keep = append(keep, s)
	}
	// a question about the code is not a request to change it or to run
	// the suite: such an offer invites work the user did not ask for
	if keep = wantedByRequest(st, t.policy, keep); len(keep) == 0 {
		return ""
	}
	ranked, pAny, d1t, err := cache.Rank(ctx, a.d1("cache:rank"), st, keep)
	if err != nil {
		a.cacheNote("rank", err) // a deadline: no block this step
		return ""
	}
	show := a.Suggest.Show
	if show == 0 {
		show = 3
	}
	// d1 asks of the best few: is this call a step toward the request?
	// Only those that are get offered, the likeliest first.
	ranked = ranked[:min(6, len(ranked))]
	rel, _, err := cache.Relevance(ctx, a.d1("cache:relevance"), st, ranked)
	if err != nil {
		a.cacheNote("relevance", err)
		return ""
	}
	var good []cache.Suggestion
	for i, s := range ranked {
		if rel[i] >= showMin {
			s.P = rel[i]
			good = append(good, s)
		}
	}
	sort.SliceStable(good, func(i, j int) bool { return good[i].P > good[j].P })
	if len(good) == 0 {
		return ""
	}
	ranked = good[:min(show, len(good))]
	f.topP = ranked[0].P
	f.offered = map[int]cache.Suggestion{}
	var lines []string
	for _, s := range ranked {
		a.offers++ // numbers are unique in the session: an old one is never mistaken
		f.offered[a.offers] = s
		if f.shown == nil {
			f.shown = map[int]cache.Suggestion{}
		}
		f.shown[a.offers] = s
		lines = append(lines, fmt.Sprintf("%d. %s", a.offers, clipOffer(s.Shown)))
		if f.passed == nil {
			f.passed = map[string]int{}
		}
		f.passed[s.Shown]++ // reset when taken
		if err := a.Cache.Mark(ctx, s.Template, cache.FateShown); err != nil {
			a.cacheNote("mark", err)
		}
	}
	block := "<fast_decisions>\n" + strings.Join(lines, "\n") + "\n</fast_decisions>"
	a.Trace.Add(trace.Record{Kind: trace.KindNode, Turn: a.turn, MS: ms(start), Node: "cache:offer", Role: "cache:offer", Text: block})
	a.send(Event{Kind: "d1", Detail: strings.Join(lines, "\n"), Prob: f.topP, Step: len(f.offered)})
	_, _ = d1t, pAny
	return block
}

func (a *Agent) cacheNote(what string, err error) {
	if err == context.DeadlineExceeded || strings.Contains(err.Error(), "deadline") {
		return
	}
	a.emit("note", "cache "+what+": "+err.Error(), 0)
}

// clipOffer shortens a long offered call for display (decision uses all of
// it).
func clipOffer(s string) string {
	s = strings.ReplaceAll(s, "\n", "⏎")
	if len(s) > 300 {
		return s[:300] + fmt.Sprintf("… (%d more characters)", len(s)-300)
	}
	return s
}

// decide runs a decision call: one of the offered calls, maybe changed.
func (a *Agent) decision(ctx context.Context, t *turn, args map[string]any) (string, error) {
	f := &t.fast
	id := 0
	switch v := args["id"].(type) {
	case float64:
		id = int(v)
	case string:
		id, _ = strconv.Atoi(strings.TrimSpace(v))
	}
	s, ok := f.shown[id] // an earlier offer of the turn can be taken too
	if id == 0 {
		return "No offered call taken; make the call yourself.", nil
	}
	if !ok {
		var have []string
		for k := range f.offered {
			have = append(have, strconv.Itoa(k))
		}
		sort.Strings(have)
		if len(have) == 0 {
			return fmt.Sprintf("error: there is no offered call %d now; make the call yourself with bash, read, edit or write", id), nil
		}
		return fmt.Sprintf("error: there is no offered call %d now; the offered calls are %s", id, strings.Join(have, ", ")), nil
	}
	if (s.Tool == "edit" || s.Tool == "write") && t.policy.readOnly() {
		t.blocked = true
		a.emit("note", "blocked a "+s.Tool+" offer: the request asks for information, not a change", 0)
		return "The request asks for information, not a change to the project. Do not edit or write files; report what you found. If the user wants a change, they must ask for it.", nil
	}
	if s.Tool == "edit" {
		o, _ := s.Args["oldString"].(string)
		n, _ := s.Args["newString"].(string)
		if o == n && args["oldString"] == nil && args["newString"] == nil {
			return "This offered edit is the line as it is. Change a value with decision(id, oldString, newString).", nil
		}
	}
	call := map[string]any{}
	for k, v := range s.Args {
		call[k] = v
	}
	oldS, _ := args["oldString"].(string)
	newS, _ := args["newString"].(string)
	fate := cache.FateTaken
	if f.forcing {
		fate = cache.FateShown // a forced take is not the LLM's choice
	}
	if oldS != "" || newS != "" {
		// the text the change applies to: the command, or an edit's new
		// text (else its file, to make the same edit in another file)
		keys := map[string][]string{"bash": {"command"}, "read": {"filePath"}, "edit": {"newString", "filePath"}}[s.Tool]
		done := false
		for _, key := range keys {
			v, _ := call[key].(string)
			if oldS != "" && strings.Count(v, oldS) == 1 {
				call[key] = strings.Replace(v, oldS, newS, 1)
				done = true
				break
			}
		}
		if !done {
			return fmt.Sprintf("error: oldString must appear exactly once in offered call %d: %s", id, s.Shown), nil
		}
		fate = cache.FateEdited
	}
	if err := a.Cache.Mark(ctx, s.Template, fate); err != nil {
		a.cacheNote("mark", err)
	}
	delete(f.passed, s.Shown)
	f.offered = nil // taken: the block is spent
	rt := recTools{a: a, t: t, source: "d1"}
	b, _ := json.Marshal(call)
	return a.call(ctx, rt, llm.ToolCall{Name: s.Tool, Args: string(b)})
}

// observe adds an executed call to the project's library, and counts an
// offered call the LLM wrote out itself as taken.
func (a *Agent) observe(t *turn, tool, argsJSON, out string, source string) {
	if a.Cache == nil {
		return
	}
	var args map[string]any
	if json.Unmarshal([]byte(argsJSON), &args) != nil {
		return
	}
	c, ok := cache.Generalize(tool, args, "/work")
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	f := &t.fast
	sargs := cache.ArgsOf(c.Tool, c.Shape, c.Values)
	if c.Tool == "edit" {
		sargs = map[string]any{"filePath": c.Values[0], "oldString": args["oldString"], "newString": args["newString"]}
		if ra, _ := args["replaceAll"].(bool); ra {
			sargs["replaceAll"] = true
		}
	}
	if source == "llm" && f.offered != nil {
		if sargs != nil {
			shown := cache.Show(c.Tool, sargs)
			for _, s := range f.offered {
				if s.Shown == shown {
					a.Cache.Mark(ctx, s.Template, cache.FateTaken)
					a.emit("note", "the LLM wrote out an offered call itself", 0)
				}
			}
		}
	}
	if !a.Learn || f.forcing {
		// forced takes are not evidence of what the LLM would do
		f.steps = append(f.steps, cache.Step{Tool: c.Tool, Args: sargs, Out: out, Call: c})
		return
	}
	id, err := a.Cache.Observe(ctx, c, args, f.prev)
	if err != nil {
		a.cacheNote("observe", err)
		return
	}
	if !f.firstOK {
		f.firstOK = true
		if err := a.Cache.AddRequest(ctx, t.task, id); err != nil {
			a.cacheNote("request", err)
		}
	}
	f.learned = append(f.learned, learnedCall{template: id, args: args, prev: f.prev})
	f.prev = id
	f.steps = append(f.steps, cache.Step{Tool: c.Tool, Args: sargs, Out: out, Template: id, Call: c})
}

// forcer is an LLM endpoint that can start a reply (llm.Client).
type forcer interface {
	ChatWith(ctx context.Context, msgs []llm.Msg, tools []llm.Tool, temperature float64, seed, maxTokens int, x llm.Extra) (llm.ChatReply, error)
	CallPrefix(ctx context.Context, tools []llm.Tool, name, param string) (prefix, stop string, err error)
}

// forced: when d1 is sure enough of an offer, the LLM's step starts as a
// decision call and the LLM only gives the number. The prompt is the same
// as the free step's, so the prompt cache holds, and a pass (0, or no
// valid number) costs a few tokens before the free step.
func (a *Agent) forced(ctx context.Context, t *turn, msgs []llm.Msg, n int) (llm.ChatReply, bool) {
	f := &t.fast
	if a.Force <= 0 || len(f.offered) == 0 || f.topP < a.Force || f.lastBad {
		return llm.ChatReply{}, false
	}
	fc, ok := a.LLM.(forcer)
	if !ok {
		return llm.ChatReply{}, false
	}
	if !namesWhatRequestNames(t.task, f.offered) {
		return llm.ChatReply{}, false // a near miss is shown, never forced
	}
	if top := topOffer(f.offered); top.Seen < routine {
		return llm.ChatReply{}, false // only a routine call of this project is forced
	}
	if !a.force.tried {
		a.force.tried = true
		p, s, err := fc.CallPrefix(ctx, loopTools, "decision", "id")
		if err != nil {
			a.emit("note", "decision calls cannot be started for this LLM: "+err.Error(), 0)
		}
		a.force.prefix, a.force.stop = p, s
	}
	if a.force.prefix == "" {
		return llm.ChatReply{}, false
	}
	start := time.Now()
	r, err := fc.ChatWith(ctx, msgs, loopTools, 0, a.Seed, 64, llm.Extra{Prefill: a.force.prefix, Stop: []string{a.force.stop}})
	if err != nil || len(r.Calls) == 0 || r.Calls[0].Name != "decision" {
		return llm.ChatReply{}, false
	}
	var args map[string]any
	json.Unmarshal([]byte(r.Calls[0].Args), &args)
	id, _ := args["id"].(float64)
	s, ok := f.offered[int(id)]
	if ok && s.Tool == "edit" && s.Args["oldString"] == s.Args["newString"] && args["newString"] == nil {
		ok = false // a revision taken unchanged would change nothing
	}
	if !ok {
		a.send(Event{Kind: "note", Detail: fmt.Sprintf("the LLM passed on the offers (%d tokens, %v)", r.GenTokens, time.Since(start).Round(time.Millisecond))})
		a.Trace.Add(trace.Record{Kind: trace.KindLLM, Turn: a.turn, Step: n, MS: ms(start), Template: "loop:forced", Text: "pass " + r.Calls[0].Args, GenTokens: r.GenTokens})
		return llm.ChatReply{}, false
	}
	r.Calls = r.Calls[:1]
	return r, true
}

// asDecision is the decision call that makes the same call as c, if one of
// the offers does: as offered, or with one span changed (in a command, or
// in an edit's new text). The step is then kept as that decision, as if
// the LLM had taken the offer.
func (a *Agent) asDecision(t *turn, c llm.ToolCall) (llm.ToolCall, bool) {
	f := &t.fast
	if len(f.shown) == 0 || (c.Name != "bash" && c.Name != "edit") {
		return c, false
	}
	var args map[string]any
	if json.Unmarshal([]byte(c.Args), &args) != nil {
		return c, false
	}
	if gc, ok := cache.Generalize(c.Name, args, "/work"); ok {
		sargs := cache.ArgsOf(gc.Tool, gc.Shape, gc.Values)
		if gc.Tool == "edit" {
			sargs = map[string]any{"filePath": gc.Values[0], "oldString": args["oldString"], "newString": args["newString"]}
		}
		if _, again := f.made[cache.Show(gc.Tool, sargs)]; sargs != nil && again {
			return c, false // the LLM repeating itself is its own doing, not a choice to keep
		}
	}
	str := func(m map[string]any, k string) string { v, _ := m[k].(string); return v }
	best, bestCost := 0, -1
	var bestOld, bestNew string
	for id, s := range f.shown {
		if s.Tool != c.Name {
			continue
		}
		var have, want string
		switch c.Name {
		case "bash":
			have, want = str(s.Args, "command"), strings.TrimSpace(str(args, "command"))
		case "edit":
			p := str(args, "filePath")
			if strings.TrimPrefix(p, "/work/") != str(s.Args, "filePath") || str(args, "oldString") != str(s.Args, "oldString") {
				continue
			}
			ra, _ := args["replaceAll"].(bool)
			sra, _ := s.Args["replaceAll"].(bool)
			if ra != sra {
				continue
			}
			have, want = str(s.Args, "newString"), str(args, "newString")
		}
		old, nw, ok := oneChange(have, want)
		if !ok {
			continue
		}
		cost := len(old) + len(nw)
		if bestCost < 0 || cost < bestCost || (cost == bestCost && id > best) {
			best, bestCost, bestOld, bestNew = id, cost, old, nw
		}
	}
	if bestCost < 0 {
		return c, false
	}
	d := map[string]any{"id": best}
	if bestCost > 0 {
		d["oldString"], d["newString"] = bestOld, bestNew
	}
	b, _ := json.Marshal(d)
	a.emit("note", fmt.Sprintf("kept as decision(%s): the LLM wrote out offer %d", string(b), best), 0)
	return llm.ToolCall{ID: c.ID, Name: "decision", Args: string(b)}, true
}

// oneChange: want is have with one span changed. old and new are that
// span, widened to whole words, with old found once in have ("" "" when
// they are the same).
func oneChange(have, want string) (old, nw string, ok bool) {
	if have == want {
		return "", "", true
	}
	p := 0
	for p < len(have) && p < len(want) && have[p] == want[p] {
		p++
	}
	s := 0
	for s < len(have)-p && s < len(want)-p && have[len(have)-1-s] == want[len(want)-1-s] {
		s++
	}
	word := func(b byte) bool {
		return b == '_' || b == '-' || b == '.' || (b >= '0' && b <= '9') || (b|0x20 >= 'a' && b|0x20 <= 'z')
	}
	// widen to whole words; have and want share the text around the change
	for p > 0 && word(have[p-1]) {
		p--
	}
	for s > 0 && word(have[len(have)-s]) {
		s--
	}
	old, nw = have[p:len(have)-s], want[p:len(want)-s]
	if old == "" || len(old) > 80 || len(nw) > 80 || strings.Count(have, old) != 1 {
		return "", "", false
	}
	kept := len(have) - len(old)
	if kept < 3 || (strings.ContainsAny(old+nw, " \n") && 2*kept < len(have)) {
		return "", "", false // most of the call changed: not a small change
	}
	return old, nw, true
}

// The fixed example the conversation starts with (Config.Examples): offers
// taken as offered, with a change, and passed on.
const exampleOffers = 7

var fastExamples = []llm.Msg{
	{Role: "user", Content: "how many lines is main.go?\n\n<fast_decisions>\n1. bash: wc -l main.go\n2. bash: ls -la\n</fast_decisions>"},
	{Role: "assistant", Calls: []llm.ToolCall{{ID: "ex1", Name: "decision", Args: `{"id": 1}`}}},
	{Role: "tool", CallID: "ex1", Content: "212 main.go"},
	{Role: "assistant", Content: "main.go has 212 lines."},
	{Role: "user", Content: "and util.go?\n\n<fast_decisions>\n3. bash: wc -l main.go\n4. bash: git status\n</fast_decisions>"},
	{Role: "assistant", Calls: []llm.ToolCall{{ID: "ex2", Name: "decision", Args: `{"id": 3, "oldString": "main.go", "newString": "util.go"}`}}},
	{Role: "tool", CallID: "ex2", Content: "48 util.go"},
	{Role: "assistant", Content: "util.go has 48 lines."},
	{Role: "user", Content: "what does notes.txt say?\n\n<fast_decisions>\n5. bash: go build ./...\n6. bash: git status\n7. bash: wc -l main.go\n</fast_decisions>"},
	{Role: "assistant", Calls: []llm.ToolCall{{ID: "ex3", Name: "decision", Args: `{"id": 0}`}}},
	{Role: "tool", CallID: "ex3", Content: "No offered call taken; make the call yourself."},
	{Role: "assistant", Calls: []llm.ToolCall{{ID: "ex4", Name: "read", Args: `{"filePath": "notes.txt"}`}}},
	{Role: "tool", CallID: "ex4", Content: "Read file notes.txt, lines 1-1\n1: buy milk"},
	{Role: "assistant", Content: "notes.txt says: buy milk."},
}

// requestNames are the paths, files, quoted strings and identifiers a
// request names ("/", "src/a.py", "go.mod", 'x y', MAX_ITEMS).
var requestNames = regexp.MustCompile("(?:^|[\\s(])(/[\\w./-]*|[\\w.-]+/[\\w./-]*|[\\w-]+\\.[A-Za-z]\\w{0,7}|[A-Za-z]\\w*_\\w+)|[\"'`]([^\"'`\\n]{1,80})[\"'`]")

// namesWhatRequestNames: when the request names something, the offer to
// force works on one of those things (the top offer: the one forcing
// favours). An offer on something else (the current folder when the
// request names /) is a near miss the LLM must change itself.
func namesWhatRequestNames(request string, offered map[int]cache.Suggestion) bool {
	var names []string
	for _, m := range requestNames.FindAllStringSubmatch(request, -1) {
		n := m[1] + m[2]
		n = strings.TrimRight(n, ".,;:?!")
		if n != "" {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return true
	}
	text := callText(topOffer(offered))
	for _, n := range names {
		if n == "/" {
			if regexp.MustCompile(`(^|\s)/(\s|$)`).MatchString(text) {
				return true
			}
			continue
		}
		if strings.Contains(text, n) {
			return true
		}
	}
	return false
}

// callText is everything an offered call works on.
func callText(s cache.Suggestion) string {
	var parts []string
	for _, k := range []string{"command", "filePath", "oldString", "newString"} {
		if v, ok := s.Args[k].(string); ok {
			parts = append(parts, v)
		}
	}
	return strings.Join(parts, " ")
}

// wantedByRequest drops offers that do work the request did not ask for.
// The request is the judge: a question about a file is answered by reading
// it, not by editing it or running the tests; after an edit, a build or
// test is the natural next step. The cache's relevance question gets some
// of these wrong ("how many tests are there?" scored a test run 0.59), so
// the cheap, certain cases are decided in code.
func wantedByRequest(st cache.State, p policy, sugs []cache.Suggestion) []cache.Suggestion {
	if p == policyAnswer {
		return nil
	}
	readOnly := p.readOnly()
	run := asksToRun(st.Request)
	lastChanged := false
	if n := len(st.Steps); n > 0 {
		switch st.Steps[n-1].Tool {
		case "edit", "write":
			lastChanged = true
		}
	}
	out := sugs[:0]
	for _, s := range sugs {
		switch {
		case s.Tool == "edit" || s.Tool == "write":
			if readOnly && !lastChanged {
				continue
			}
		case verifyFamily(s.Template.Family) && !run && !lastChanged:
			continue
		}
		out = append(out, s)
	}
	return out
}

// verifyFamilies are calls that run a project's tests or build: worth
// offering after a change, or when asked to run them, not to answer a
// question about the project.
func verifyFamily(family string) bool {
	for _, p := range []string{"go test", "go build", "go vet", "pytest", "unittest", "py_compile", "make",
		"npm test", "npm run", "pnpm", "yarn", "cargo test", "cargo build", "cargo check", "ruff", "mypy",
		"golangci-lint", "eslint", "tsc", "shellcheck", "terraform validate"} {
		if strings.HasPrefix(family, p) || strings.Contains(family, " "+p) {
			return true
		}
	}
	return false
}

// routine is how often a call must have succeeded in the project before
// the LLM's step may be started as taking it.
const routine = 2

// topOffer is the offer d1 favours most.
func topOffer(offered map[int]cache.Suggestion) cache.Suggestion {
	best, top := cache.Suggestion{}, -1.0
	for _, s := range offered {
		if s.P > top {
			best, top = s, s.P
		}
	}
	return best
}
