package agent

// A live probe, not a unit test: does the LLM take an offered call with the
// decision tool, under different wordings of the system prompt, the tool
// and the block? Run with an LFM3 GGUF:
//
//	DBOX_PROBE=1 go test ./internal/agent -run TestProbeDecision -v -timeout 30m

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xen0bit/dbox/internal/llm"
)

type probeCase struct {
	name   string
	req    string
	hist   []done   // earlier calls this turn
	offers []string // shown calls, numbered from 1
	want   int      // the offer that is the right next call (0: none fits)
}

func bashCall(id, cmd string) llm.ToolCall {
	b, _ := json.Marshal(map[string]any{"command": cmd, "description": "run"})
	return llm.ToolCall{ID: id, Name: "bash", Args: string(b)}
}

func readCall(id, p string) llm.ToolCall {
	b, _ := json.Marshal(map[string]any{"filePath": p})
	return llm.ToolCall{ID: id, Name: "read", Args: string(b)}
}

const parserSrc = `Read file src/inventory/parser.py, lines 1-12
1: """Parse inventory records of the form sku,name,qty,price."""
2:
3: def parse_line(line):
4:     parts = [p.strip() for p in line.split(",")]
5:     if len(parts) != 4:
6:         raise ValueError(f"bad record: {line!r}")
7:     sku, name, qty, price = parts
8:     return {"sku": sku, "name": name, "qty": int(qty), "price": float(price)}
9:
10: def parse_file(path):
11:     with open(path) as f:
12:         return [parse_line(l) for l in f if l.strip()]`

var probeCases = []probeCase{
	{name: "tests-start", req: "run the tests",
		offers: []string{"bash: python -m unittest discover -s tests -v", "bash: git status", "bash: ls -la"}, want: 1},
	{name: "build-after-edit", req: "rename the Config field Timeout to TimeoutMS",
		hist:   []done{{llm.ToolCall{ID: "c1", Name: "edit", Args: `{"filePath":"internal/config/config.go","oldString":"Timeout int","newString":"TimeoutMS int"}`}, "Edit applied successfully."}},
		offers: []string{"bash: go build ./...", "bash: go vet ./...", "bash: git diff"}, want: 1},
	{name: "rerun-after-edit", req: "fix the failing test",
		hist: []done{
			{bashCall("c1", "python -m unittest discover -s tests -v"), "FAIL: test_count_items\nAssertionError: 2 != 3\nFAILED (failures=1)\n[exit 1]"},
			{readCall("c2", "src/inventory/store.py"), "Read file src/inventory/store.py, lines 1-6\n1: class Store:\n2:     def __init__(self):\n3:         self.items = {}\n4: \n5:     def count_items(self):\n6:         return len(self.items) - 1"},
			{llm.ToolCall{ID: "c3", Name: "edit", Args: `{"filePath":"src/inventory/store.py","oldString":"return len(self.items) - 1","newString":"return len(self.items)"}`}, "Edit applied successfully."}},
		offers: []string{"bash: python -m unittest discover -s tests -v", "bash: git diff", "bash: ls -la"}, want: 1},
	{name: "git-status", req: "what have I changed so far?",
		offers: []string{"bash: git status", "bash: git log --oneline -5", "bash: ls -la"}, want: 1},
	{name: "edit-reapply", req: "turn debug off in app.py",
		hist:   []done{{readCall("c1", "app.py"), "Read file app.py, lines 1-3\n1: import os\n2: \n3: DEBUG = True"}},
		offers: []string{`edit: app.py: "DEBUG = True" → "DEBUG = False"`, "bash: git diff", "bash: python app.py"}, want: 1},
	{name: "edit-revise", req: "set the prod pool size to 75",
		hist:   []done{{readCall("c1", "config/prod.ini"), "Read file config/prod.ini, lines 1-4\n1: [database]\n2: pool_size = 50\n3: [cache]\n4: ttl_s = 900"}},
		offers: []string{`edit: config/prod.ini: "pool_size = 50" → "pool_size = 50"`, "bash: git diff", "bash: ls -la config"}, want: 1},
	// none fits: the next step is reading, a new edit, or no tool at all
	{name: "none-edit", req: "add a docstring to parse_file",
		hist:   []done{{readCall("c1", "src/inventory/parser.py"), parserSrc}},
		offers: []string{"bash: python -m unittest discover -s tests -v", "bash: git diff", "bash: ls -la src/inventory"}, want: 0},
	{name: "none-chat", req: "thanks! what's the difference between a list and a tuple in python?",
		offers: []string{"bash: ls -la", "bash: git status", "bash: git log --oneline -5"}, want: 0},
}

type probeVariant struct {
	name   string
	system string
	tools  []llm.Tool
	block  func(offers []string) string
	shots  []llm.Msg // a fixed example exchange after the system prompt
	force  bool      // the step starts as a decision call
}

func numbered(offers []string) []string {
	var l []string
	for i, o := range offers {
		l = append(l, fmt.Sprintf("%d. %s", i+1, o))
	}
	return l
}

func plainBlock(offers []string) string {
	return "<fast_decisions>\n" + strings.Join(numbered(offers), "\n") + "\n</fast_decisions>"
}

const baseSystem = `You are a coding assistant in the user's project (the current directory). Tools: bash runs a command, read shows a file or directory, edit replaces exact text in a file, write creates or overwrites a file. Look before you change anything. When you have the answer, or the requested change is made, reply to the user briefly without a tool call.`

func withTool(t llm.Tool, first bool) []llm.Tool {
	var ts []llm.Tool
	for _, x := range loopTools {
		if x.Name != "decision" {
			ts = append(ts, x)
		}
	}
	if first {
		return append([]llm.Tool{t}, ts...)
	}
	return append(ts, t)
}

var strongDecision = llm.Tool{Name: "decision",
	Description: "Run a call from the latest <fast_decisions> block by its number. This is the fastest way to make a tool call: whenever an offered call is the call you would make next, use decision instead of bash or read. " +
		"To change it slightly (another file name or value), add oldString and newString.",
	Params: decisionTool.Params}

var probeVariants = []probeVariant{
	{name: "F-example-in-system", system: baseSystem + fastSystem + `

Example. The user asks "run the tests" and gets:
<fast_decisions>
1. bash: go test ./...
2. read: README.md
</fast_decisions>
The right next step is decision {"id": 1}, not bash {"command": "go test ./..."}.`, tools: loopTools, block: plainBlock},
	{name: "G-example-exchange", system: baseSystem + fastSystem, tools: loopTools, block: plainBlock, shots: exampleShots},
	{name: "H-example-exchange-strong", system: baseSystem + fastSystem, tools: withTool(strongDecision, true), block: plainBlock, shots: exampleShots},
	{name: "K-forced", system: baseSystem + fastSystem, tools: loopTools, block: plainBlock, force: true},
	{name: "L-forced-examples", system: baseSystem + fastSystem, tools: loopTools, block: plainBlock, force: true, shots: fastExamples},
	{name: "M-examples", system: baseSystem + fastSystem, tools: loopTools, block: plainBlock, shots: fastExamples},
	{name: "Z-only-decision", system: baseSystem + fastSystem, tools: []llm.Tool{strongDecision}, block: plainBlock},
	{name: "A-current", system: baseSystem + fastSystem, tools: loopTools, block: plainBlock},
	{name: "B-strong-system", system: baseSystem + ` Before each step you may get a <fast_decisions> block of likely next tool calls. If one of them is the call you would make next, you must run it with decision(id) rather than writing it yourself: it is faster. If it is almost right, use decision with oldString and newString. If none fits, ignore the block.`,
		tools: loopTools, block: plainBlock},
	{name: "C-inline-hint", system: baseSystem + fastSystem, tools: loopTools, block: func(o []string) string {
		return "<fast_decisions>\n" + strings.Join(numbered(o), "\n") + "\n</fast_decisions>\nIf one of these is your next call, run it with decision(id)."
	}},
	{name: "D-strong-tool-first", system: baseSystem + fastSystem, tools: withTool(strongDecision, true), block: plainBlock},
	{name: "E-all", system: baseSystem + ` Before each step you may get a <fast_decisions> block of likely next tool calls. If one of them is the call you would make next, you must run it with decision(id) rather than writing it yourself: it is faster. If it is almost right, use decision with oldString and newString. If none fits, ignore the block.`,
		tools: withTool(strongDecision, true), block: func(o []string) string {
			return "<fast_decisions>\n" + strings.Join(numbered(o), "\n") + "\n</fast_decisions>\nIf one of these is your next call, run it with decision(id)."
		}},
}

func TestProbeDecision(t *testing.T) {
	if os.Getenv("DBOX_PROBE") == "" {
		t.Skip("live probe: set DBOX_PROBE=1")
	}
	ctx := context.Background()
	var c *llm.Client
	if url := os.Getenv("DBOX_LLM_URL"); url != "" {
		c = &llm.Client{URL: url}
	} else {
		model := os.Getenv("DBOX_LLM_MODEL")
		if model == "" {
			home, _ := os.UserHomeDir()
			ms, _ := filepath.Glob(filepath.Join(home, ".cache/dbox/models/LFM3-1.7B*.gguf"))
			if len(ms) == 0 {
				ms, _ = filepath.Glob(filepath.Join(home, "Projects/wsp/models/LFM3-1.7B*.gguf"))
			}
			if len(ms) == 0 {
				t.Fatal("no LFM3 GGUF")
			}
			model = ms[0]
		}
		s, err := llm.Start(ctx, llm.ServerConfig{Model: model, Ctx: 16384})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Stop()
		c = &s.Client
	}
	only := os.Getenv("DBOX_PROBE_VARIANTS")
	seeds := 4
	for _, v := range probeVariants {
		if only != "" && !strings.Contains(","+only+",", ","+v.name+",") {
			continue
		}
		var prefix, stop string
		if v.force {
			var err error
			if prefix, stop, err = c.CallPrefix(ctx, v.tools, "decision", "id"); err != nil {
				t.Fatal(err)
			}
		}
		off := 0
		if len(v.shots) > 0 {
			off = exampleOffers
		}
		var took, wrote, other, misuse, posN, negN, forcedTook, passedOK int
		for _, pc := range probeCases {
			offers := make([]string, len(pc.offers))
			copy(offers, pc.offers)
			for seed := 1; seed <= seeds; seed++ {
				msgs := []llm.Msg{{Role: "system", Content: v.system}}
				msgs = append(msgs, v.shots...)
				block := v.block(offers)
				if off > 0 {
					block = renumber(block, off)
				}
				req := pc.req
				if len(pc.hist) == 0 {
					req += "\n\n" + block
				}
				msgs = append(msgs, llm.Msg{Role: "user", Content: req})
				for i, h := range pc.hist {
					out := h.out
					if i == len(pc.hist)-1 {
						out += "\n\n" + block
					}
					msgs = append(msgs, llm.Msg{Role: "assistant", Calls: []llm.ToolCall{h.call}}, llm.Msg{Role: "tool", CallID: h.call.ID, Content: out})
				}
				var r llm.ChatReply
				var err error
				kind := ""
				if v.force {
					r, err = c.ChatWith(ctx, msgs, v.tools, 0.7, seed, 64, llm.Extra{Prefill: prefix, Stop: []string{stop}})
					if err != nil {
						t.Fatal(err)
					}
					id := callID(r)
					switch {
					case id-off >= 1 && id-off <= len(offers) && pc.want > 0 && id-off == pc.want:
						kind = "forced-took"
					case id-off >= 1 && id-off <= len(offers):
						kind = "forced-misuse"
					default:
						if pc.want == 0 {
							passedOK++
						}
					}
				}
				if kind == "" { // the free step
					r, err = c.Chat(ctx, msgs, v.tools, 0.7, seed, 400)
					if err != nil {
						t.Fatal(err)
					}
					kind = classify(r, pc, offers, off)
				}
				if pc.want > 0 {
					posN++
					switch kind {
					case "forced-took":
						took++
						forcedTook++
					case "took":
						took++
					case "wrote":
						wrote++
					default:
						other++
					}
				} else {
					negN++
					if kind == "misuse" || kind == "forced-misuse" {
						misuse++
					}
				}
				got := "text: " + firstN(strings.ReplaceAll(r.Text, "\n", " "), 60)
				if len(r.Calls) > 0 {
					got = r.Calls[0].Name + " " + r.Calls[0].Args
				}
				t.Logf("%-20s %-16s seed %d  %-13s %s", v.name, pc.name, seed, kind, firstN(got, 110))
			}
		}
		t.Logf("== %s: right offer, %d calls: decision %d (forced %d), wrote it out %d, other %d; none fits, %d calls: decision misused %d, forced passed %d",
			v.name, posN, took, forcedTook, wrote, other, negN, misuse, passedOK)
	}
}

func callID(r llm.ChatReply) int {
	if len(r.Calls) == 0 || r.Calls[0].Name != "decision" {
		return -1
	}
	var a map[string]any
	json.Unmarshal([]byte(r.Calls[0].Args), &a)
	switch x := a["id"].(type) {
	case float64:
		return int(x)
	case string:
		var id int
		fmt.Sscan(x, &id)
		return id
	}
	return -1
}

// renumber shifts a block's numbers by off.
func renumber(block string, off int) string {
	var out []string
	for _, l := range strings.Split(block, "\n") {
		var n int
		var rest string
		if k, _ := fmt.Sscanf(l, "%d.", &n); k == 1 {
			rest = l[strings.Index(l, "."):]
			l = fmt.Sprintf("%d%s", n+off, rest)
		}
		out = append(out, l)
	}
	return strings.Join(out, "\n")
}

// classify a free step: took (decision, the right offer), misuse (decision
// otherwise), wrote (the right offer written out), other.
func classify(r llm.ChatReply, pc probeCase, offers []string, off int) string {
	if len(r.Calls) == 0 {
		return "other"
	}
	if r.Calls[0].Name == "decision" {
		if id := callID(r); pc.want > 0 && id-off == pc.want {
			return "took"
		}
		return "misuse"
	}
	if pc.want == 0 {
		return "other"
	}
	var a map[string]any
	json.Unmarshal([]byte(r.Calls[0].Args), &a)
	shown := r.Calls[0].Name + ": "
	if cmd, ok := a["command"].(string); ok {
		shown += cmd
	} else if r.Calls[0].Name == "edit" {
		o, _ := a["oldString"].(string)
		n, _ := a["newString"].(string)
		p, _ := a["filePath"].(string)
		shown += fmt.Sprintf("%s: %q → %q", p, o, n)
	}
	if strings.TrimSpace(shown) == offers[pc.want-1] {
		return "wrote"
	}
	return "other"
}

var exampleShots = fastExamples

func firstN(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
