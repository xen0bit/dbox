package cache

import (
	"reflect"
	"testing"
)

func TestGeneralizeBash(t *testing.T) {
	cases := []struct {
		cmd, shape, family string
		values             []string
	}{
		{"git status", "git status", "git status", nil},
		{"git diff HEAD~1 -- src/a.go", "git diff ⟨path⟩ -- ⟨path⟩", "git diff", []string{"HEAD~1", "src/a.go"}},
		{"git checkout main", "git checkout ⟨arg⟩", "git checkout", []string{"main"}},
		{"find . -name '*.go' | xargs grep -l TODO", "find ⟨path⟩ -name ⟨path⟩ | xargs grep -l ⟨arg⟩", "find", []string{".", "'*.go'", "TODO"}},
		{"ls -la", "ls -la", "ls", nil},
		{"ls -la src/", "ls -la ⟨path⟩", "ls", []string{"src/"}},
		{`rg -n "parseConfig" internal --glob '*.go'`, "rg -n ⟨arg⟩ ⟨arg⟩ --glob ⟨path⟩", "rg", []string{`"parseConfig"`, "internal", `'*.go'`}},
		{`grep -rn "two words" .`, "grep -rn ⟨str⟩ ⟨path⟩", "grep", []string{`"two words"`, "."}},
		{"cd /tmp/x && python3 -c 'print(1)'", "cd ⟨path⟩ && python3 -c ⟨str⟩", "python3", []string{"/tmp/x", "'print(1)'"}},
		{"cd /home/u/proj && go test ./... 2>&1 | tail -20", "go test ⟨path⟩ 2>&1 | tail -⟨num⟩", "go test", []string{"./...", "20"}},
		{"python3 -m pytest tests/test_x.py -x -q", "python3 -m pytest ⟨path⟩ -x -q", "python3 -m pytest", []string{"tests/test_x.py"}},
		{"curl -s https://example.com/api?x=1 | head -c 4000", "curl -s ⟨url⟩ | head -c ⟨num⟩", "curl", []string{"https://example.com/api?x=1", "4000"}},
		{"git show 3fa4c2b1", "git show ⟨hash⟩", "git show", []string{"3fa4c2b1"}},
		{"FOO=bar ./run.sh --port=8080", "FOO=⟨arg⟩ ⟨path⟩ --port=⟨num⟩", "run.sh", []string{"bar", "./run.sh", "8080"}},
		{"python3 - <<'EOF'\nprint(1)\nEOF", "python3 - <<'EOF'\n⟨script⟩EOF", "python3", []string{"print(1)\n"}},
		{"wc -l $(find . -name '*.go')", "wc -l ⟨str⟩", "wc", []string{"$(find . -name '*.go')"}},
	}
	for _, c := range cases {
		got, ok := Generalize("bash", map[string]any{"command": c.cmd}, "/home/u/proj")
		if !ok || got.Shape != c.shape || got.Family != c.family || !reflect.DeepEqual(got.Values, c.values) {
			t.Errorf("%q:\n got  %q %q %q\n want %q %q %q", c.cmd, got.Shape, got.Family, got.Values, c.shape, c.family, c.values)
			continue
		}
		if back := Fill(got.Shape, got.Values); back != relCmd(c.cmd, "/home/u/proj") {
			t.Errorf("%q: Fill gives %q", c.cmd, back)
		}
	}
}

func TestGeneralizeFiles(t *testing.T) {
	c, _ := Generalize("read", map[string]any{"filePath": "/home/u/proj/src/main.go"}, "/home/u/proj")
	if c.Shape != "⟨path⟩" || c.Family != "read .go" || c.Values[0] != "src/main.go" {
		t.Fatal(c)
	}
	c, _ = Generalize("grep", map[string]any{"pattern": "TODO", "include": "*.py", "path": "/home/u/proj/lib"}, "/home/u/proj")
	if c.Shape != "rg -n ⟨arg⟩ --glob ⟨path⟩ ⟨arg⟩" || c.Family != "rg" {
		t.Fatal(c)
	}
}
