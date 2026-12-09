package cache

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
)

// v1Fixture writes an opencode v1 database: one session, a request, and
// four calls (one failed, one of a tool dbox does not have).
func v1Fixture(t *testing.T, sessions ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "oc.db")
	db, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		`CREATE TABLE session(id TEXT PRIMARY KEY, directory TEXT)`,
		`CREATE TABLE message(id TEXT PRIMARY KEY, session_id TEXT, data TEXT)`,
		`CREATE TABLE part(id TEXT PRIMARY KEY, message_id TEXT, session_id TEXT, time_created INTEGER, data TEXT)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	js := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	tool := func(name, status string, in map[string]any) string {
		return js(map[string]any{"type": "tool", "tool": name, "state": map[string]any{"status": status, "input": in}})
	}
	for _, s := range sessions {
		db.Exec(`INSERT INTO session VALUES(?, '/w/proj')`, s)
		db.Exec(`INSERT INTO message VALUES(?, ?, ?)`, s+"u", s, js(map[string]any{"role": "user"}))
		db.Exec(`INSERT INTO message VALUES(?, ?, ?)`, s+"a", s, js(map[string]any{"role": "assistant"}))
		parts := []struct{ msg, data string }{
			{"u", js(map[string]any{"type": "text", "text": "find where config is parsed"})},
			{"a", tool("grep", "completed", map[string]any{"pattern": "parseConfig", "path": "/w/proj"})},
			{"a", tool("read", "completed", map[string]any{"filePath": "/w/proj/config.go"})},
			{"a", tool("bash", "error", map[string]any{"command": "go tset"})},
			{"a", tool("webfetch", "completed", map[string]any{"url": "x"})},
			{"a", tool("bash", "completed", map[string]any{"command": "go test ./...", "description": "Run the tests"})},
		}
		for i, pt := range parts {
			db.Exec(`INSERT INTO part VALUES(?, ?, ?, ?, ?)`, fmt.Sprintf("%s%02d", s, i), s+pt.msg, s, i, pt.data)
		}
	}
	return p
}

func TestHarvestV1(t *testing.T) {
	ctx := context.Background()
	src, err := OpenSource(v1Fixture(t, "s1", "s2", "s3"))
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	h := NewHarvest()
	if err := src.Each(ctx, func(e Event) error { h.Add(e, true); return nil }); err != nil {
		t.Fatal(err)
	}
	if h.Sessions != 3 || h.Calls != 9 || h.Skipped != 6 {
		t.Fatalf("sessions %d calls %d skipped %d", h.Sessions, h.Calls, h.Skipped)
	}
	d, err := Open(filepath.Join(t.TempDir(), "seed.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if kept, err := h.Write(ctx, d, 2); err != nil || kept != 3 {
		t.Fatalf("kept %d, %v", kept, err)
	}
	q := func(s string, args ...any) (n int) {
		if err := d.SQL().QueryRow(s, args...).Scan(&n); err != nil {
			t.Fatal(s, err)
		}
		return
	}
	// rg → read .go → go test, three times; the turn starts at rg
	if n := q(`SELECT e.n FROM edge e JOIN template a ON a.id = e.prev JOIN template b ON b.id = e.next WHERE a.family = 'rg' AND b.family = 'read .go'`); n != 3 {
		t.Fatalf("rg → read edge %d", n)
	}
	if n := q(`SELECT e.n FROM edge e JOIN template b ON b.id = e.next WHERE e.prev = 0 AND b.family = 'rg'`); n != 3 {
		t.Fatalf("start → rg edge %d", n)
	}
	if n := q(`SELECT count(*) FROM request_fts WHERE request_fts MATCH 'config'`); n != 3 {
		t.Fatalf("requests found %d", n)
	}
	if n := q(`SELECT n FROM note WHERE text = 'Run the tests'`); n != 3 {
		t.Fatalf("note %d", n)
	}
}

func TestObserve(t *testing.T) {
	ctx := context.Background()
	d, err := Open(filepath.Join(t.TempDir(), "lib.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	args := map[string]any{"command": "git status", "description": "Show status"}
	c, _ := Generalize("bash", args, "")
	a, err := d.Observe(ctx, c, args, 0)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := d.Observe(ctx, c, args, a)
	if a != b {
		t.Fatal("same call, two templates")
	}
	var seen, inst, edges int
	d.SQL().QueryRow(`SELECT seen FROM template WHERE id = ?`, a).Scan(&seen)
	d.SQL().QueryRow(`SELECT seen FROM instance WHERE template = ?`, a).Scan(&inst)
	d.SQL().QueryRow(`SELECT count(*) FROM edge`).Scan(&edges)
	if seen != 2 || inst != 2 || edges != 2 {
		t.Fatalf("seen %d instance %d edges %d", seen, inst, edges)
	}
}
