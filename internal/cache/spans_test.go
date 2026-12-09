package cache

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xen0bit/dbox/internal/decide"
)

// pickModel chooses the option key containing pick, at p.
type pickModel struct {
	pick string
	p    float64
}

func (m pickModel) Ask(_ context.Context, _ any, qs map[string]any) (*decide.Answers, error) {
	out := map[string]any{}
	for id, q := range qs {
		if qm, ok := q.(map[string]any); ok && qm["type"] == "choice" {
			for k := range qm["criteria"].(map[string]any) {
				if strings.Contains(k, m.pick) {
					out[id] = map[string]any{"type": "choice", "probabilities": map[string]any{k: m.p}}
				}
			}
		}
	}
	return &decide.Answers{Raw: out}, nil
}

func spanFile(t *testing.T, body string) (string, Reader) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "main.py")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path, func(rel string) ([]byte, error) { return os.ReadFile(path) }
}

func StateAt(request, file string) State {
	return State{Request: request, Steps: []Step{{Tool: "read", Args: map[string]any{"filePath": file}}}}
}

func TestSpansSingleLine(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "library.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, read := spanFile(t, "# settings\nMAX_ITEMS = 100  # TODO\nprint('hi')\n")
	sugs, err := db.Spans(context.Background(), nil, StateAt("Change MAX_ITEMS to 300", "main.py"), read, 1)
	if err != nil || len(sugs) != 1 {
		t.Fatalf("spans %d, %v", len(sugs), err)
	}
	s := sugs[0]
	if s.Tool != "edit" || s.Args["filePath"] != "main.py" ||
		s.Args["oldString"] != "MAX_ITEMS = 100  # TODO" || s.Args["newString"] != "MAX_ITEMS = 100  # TODO" {
		t.Fatalf("span %+v", s)
	}
	if s.Template.Tool != "edit" || !strings.HasPrefix(s.Template.Family, "edit ") {
		t.Fatalf("template %+v", s.Template)
	}
}

func TestSpansChooses(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "library.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, read := spanFile(t, "# config\ntimeout = 90\ntimeout = 120\n")
	sugs, err := db.Spans(context.Background(), pickModel{pick: "120", p: 0.9}, StateAt("Change the prod timeout to 120", "main.py"), read, 1)
	if err != nil || len(sugs) != 1 {
		t.Fatalf("spans %d, %v", len(sugs), err)
	}
	if got := sugs[0].Args["oldString"]; got != "timeout = 120" {
		t.Fatalf("old %q", got)
	}
}

func TestSpansNeedsValueAndRead(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "library.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, read := spanFile(t, "MAX_ITEMS = 100\n")
	if sugs, _ := db.Spans(context.Background(), nil, StateAt("Fix MAX_ITEMS", "main.py"), read, 1); len(sugs) != 0 {
		t.Fatal("a request with no new value got a span")
	}
	st := State{Request: "Change MAX_ITEMS to 300", Steps: []Step{{Tool: "bash", Args: map[string]any{"command": "ls"}}}}
	if sugs, _ := db.Spans(context.Background(), nil, st, read, 1); len(sugs) != 0 {
		t.Fatal("a span was offered without a read")
	}
}
