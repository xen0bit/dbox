package cache

import (
	"context"
	"io/fs"
	"path/filepath"
	"testing"
)

func TestEdits(t *testing.T) {
	ctx := context.Background()
	d, err := Open(filepath.Join(t.TempDir(), "library.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for _, a := range []map[string]any{
		{"filePath": "/work/config/prod.ini", "oldString": "pool_size = 50", "newString": "pool_size = 80"},
		{"filePath": "/work/app.py", "oldString": "DEBUG = True", "newString": "DEBUG = False"},
		{"filePath": "/work/gone.py", "oldString": "x", "newString": "y"},
	} {
		c, _ := Generalize("edit", a, "/work")
		if _, err := d.Observe(ctx, c, a, 0); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		"config/prod.ini": "[database]\npool_size = 80\n", // the edit was made: revise it
		"app.py":          "DEBUG = True\n",               // undone: the same edit again
	}
	read := func(p string) ([]byte, error) {
		if s, ok := files[p]; ok {
			return []byte(s), nil
		}
		return nil, fs.ErrNotExist
	}
	st := State{Request: "set the pool size to 100", Dir: "/work",
		Steps: []Step{{Tool: "read", Args: map[string]any{"filePath": "config/prod.ini"}}}}
	got, err := d.Edits(ctx, st, read, 4)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`edit: config/prod.ini: "pool_size = 80" → "pool_size = 80"`, // touched this turn: first
		`edit: app.py: "DEBUG = True" → "DEBUG = False"`,
	}
	if len(got) != len(want) {
		t.Fatalf("got %d offers: %v", len(got), got)
	}
	for i := range want {
		if got[i].Shown != want[i] {
			t.Errorf("offer %d: %s, want %s", i, got[i].Shown, want[i])
		}
	}
}
