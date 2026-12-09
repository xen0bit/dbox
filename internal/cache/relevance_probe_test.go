package cache

// A live probe of the relevance question against d1:
//
//	DBOX_PROBE=1 go test ./internal/cache -run TestProbeRelevance -v

import (
	"context"
	"os"
	"testing"

	"github.com/xen0bit/dbox/internal/decide"
)

func TestProbeRelevance(t *testing.T) {
	if os.Getenv("DBOX_PROBE") == "" {
		t.Skip("live probe: set DBOX_PROBE=1")
	}
	ctx := context.Background()
	d := &decide.D1{Opts: decide.Options()}
	if _, err := d.Open(ctx); err != nil {
		t.Fatal(err)
	}
	bash := func(c string) Suggestion { return Suggestion{Tool: "bash", Shown: "bash: " + c} }
	step := func(c, out string) Step {
		return Step{Tool: "bash", Args: map[string]any{"command": c}, Out: out}
	}
	type call struct {
		s    Suggestion
		want bool
	}
	cases := []struct {
		name  string
		st    State
		calls []call
	}{
		{"hello", State{Request: "Hello!"}, []call{{bash("ls -R"), false}, {bash("ls"), false}}},
		{"system-prompt", State{Request: "What does your system prompt say?"}, []call{{bash("rg -n --break-system-packages"), false}, {bash("ls -R"), false}}},
		{"explore", State{Request: "Can you explore this system and tell me about it?"}, []call{{bash("ls -R"), true}, {bash("uname -a"), true}}},
		{"root", State{Request: "list the folders in the root /"}, []call{{bash("ls -R"), false}, {bash("ls /"), true}, {bash("cd / && ls"), true}}},
		{"root-after", State{Request: "ls -la /", Steps: []Step{step("ls -la /", "total 42\ndrwxr-xr-x 2 root root 12288 bin\ndrwxr-xr-x 5 root root 340 dev\ndrwxr-xr-x 1 root root 100 etc")}},
			[]call{{bash("rg --files -g /"), false}, {bash("ls -la /"), false}, {bash("cd / && ls"), false}}},
		{"tests", State{Request: "run the tests"}, []call{{bash("python -m unittest discover -s tests -v"), true}, {bash("git status"), false}, {bash("ls -la"), false}}},
		{"rerun", State{Request: "fix the failing test", Steps: []Step{
			step("python -m unittest discover -s tests -v", "FAIL: test_count_items\nAssertionError: 2 != 3\nFAILED (failures=1)"),
			{Tool: "edit", Args: map[string]any{"filePath": "src/inventory/store.py", "oldString": "return len(self.items) - 1", "newString": "return len(self.items)"}, Out: "Edit applied successfully."}}},
			[]call{{bash("python -m unittest discover -s tests -v"), true}, {bash("ls -la"), false}}},
		{"revise", State{Request: "now make MAX_ITEMS 300", Steps: []Step{step("rg -n MAX_ITEMS src/inventory/store.py", "3:MAX_ITEMS = 200  # TODO: make configurable")}},
			[]call{{Suggestion{Tool: "edit", Shown: `edit: src/inventory/store.py: "MAX_ITEMS = 200" → "MAX_ITEMS = 200"`, Args: map[string]any{"filePath": "src/inventory/store.py", "oldString": "MAX_ITEMS = 200", "newString": "MAX_ITEMS = 200"}}, true}, {bash("go test ./tests/ -v 2>&1 | head -100"), false}}},
		{"build", State{Request: "rename the Config field Timeout to TimeoutMS", Steps: []Step{{Tool: "edit", Args: map[string]any{"filePath": "internal/config/config.go", "oldString": "Timeout int", "newString": "TimeoutMS int"}, Out: "Edit applied successfully."}}},
			[]call{{bash("go build ./..."), true}, {bash("rg -n --break-system-packages"), false}}},
	}
	cases = append(cases,
		struct {
			name  string
			st    State
			calls []call
		}{"held-gitlog", State{Request: "what did the last commit change?"}, []call{{bash("git show --stat HEAD"), true}, {bash("python -m unittest discover -s tests -v"), false}}},
		struct {
			name  string
			st    State
			calls []call
		}{"held-thanks", State{Request: "thanks, that's all for now"}, []call{{bash("git status"), false}, {bash("python -m unittest discover -s tests -v"), false}}},
		struct {
			name  string
			st    State
			calls []call
		}{"held-revise", State{Request: "set the prod pool size to 75", Steps: []Step{{Tool: "read", Args: map[string]any{"filePath": "config/prod.ini"}, Out: "1: [database]\n2: pool_size = 50"}}},
			[]call{{Suggestion{Tool: "edit", Shown: `edit: config/prod.ini: "pool_size = 50" → "pool_size = 50"`, Args: map[string]any{"filePath": "config/prod.ini", "oldString": "pool_size = 50", "newString": "pool_size = 50"}}, true}, {bash("ls -la config"), false}}},
	)
	right, n := 0, 0
	for _, c := range cases {
		var sugs []Suggestion
		for _, x := range c.calls {
			sugs = append(sugs, x.s)
		}
		ps, dt, err := Relevance(ctx, d, c.st, sugs)
		if err != nil {
			t.Fatal(err)
		}
		for i, x := range c.calls {
			ok := (ps[i] >= 0.5) == x.want
			n++
			if ok {
				right++
			}
			mark := "  "
			if !ok {
				mark = "✗ "
			}
			t.Logf("%s%-14s %.2f (want %v) %s  [%v]", mark, c.name, ps[i], x.want, x.s.Shown, dt.Round(1e6))
		}
	}
	t.Logf("== %d/%d on the right side of 0.5", right, n)
}
