package cache

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// Edit offers come from this project's earlier edits (the seed keeps no
// arguments). An earlier edit is offered when it applies to a file as the
// file is now:
//   - its oldString is in the file: the same edit again (a change undone,
//     or the same fix on a fresh copy);
//   - its newString is in the file: a revision of that edit, offered with
//     the new text unchanged, for the LLM to take with decision(id, old,
//     new), which changes the new text (another value, another name).
// Code checks the file, so an offered edit always finds its text.

// Reader reads a project file (relative path) as it is now.
type Reader func(rel string) ([]byte, error)

// Edits are the earlier edits that apply now, those of files touched this
// turn first, then the most recent.
func (d *DB) Edits(ctx context.Context, st State, read Reader, max int) ([]Suggestion, error) {
	if read == nil || max <= 0 {
		return nil, nil
	}
	rows, err := d.db.QueryContext(ctx, `SELECT t.id, t.family, t.shape, i.args FROM instance i JOIN template t ON t.id = i.template
		WHERE t.tool = 'edit' ORDER BY i.last_used DESC, i.id DESC LIMIT 80`)
	if err != nil {
		return nil, err
	}
	type past struct {
		t    Template
		args map[string]any
	}
	var ps []past
	for rows.Next() {
		var p past
		var a string
		if err := rows.Scan(&p.t.ID, &p.t.Family, &p.t.Shape, &a); err != nil {
			rows.Close()
			return nil, err
		}
		p.t.Tool = "edit"
		if json.Unmarshal([]byte(a), &p.args) == nil {
			ps = append(ps, p)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	touched := map[string]bool{}
	for _, s := range st.Steps {
		if p, ok := s.Args["filePath"].(string); ok {
			touched[relPath(p, st.Dir)] = true
		}
	}
	files := map[string]string{} // read once each
	const maxFiles = 12
	content := func(p string) (string, bool) {
		if c, ok := files[p]; ok {
			return c, c != ""
		}
		if len(files) >= maxFiles {
			return "", false
		}
		b, err := read(p)
		if err != nil || len(b) > 1<<20 {
			files[p] = ""
			return "", false
		}
		files[p] = string(b)
		return files[p], true
	}
	var first, rest []Suggestion
	seen := map[string]bool{}
	for _, p := range ps {
		if ctx.Err() != nil {
			break
		}
		fp, _ := p.args["filePath"].(string)
		fp = relPath(fp, st.Dir)
		oldS, _ := p.args["oldString"].(string)
		newS, _ := p.args["newString"].(string)
		if fp == "" || oldS == newS {
			continue
		}
		c, ok := content(fp)
		if !ok {
			continue
		}
		var args map[string]any
		switch {
		case oldS != "" && strings.Contains(c, oldS):
			args = map[string]any{"filePath": fp, "oldString": oldS, "newString": newS}
		case newS != "" && strings.Contains(c, newS):
			args = map[string]any{"filePath": fp, "oldString": newS, "newString": newS}
		default:
			continue
		}
		if ra, _ := p.args["replaceAll"].(bool); ra {
			args["replaceAll"] = true
		}
		sh := Show("edit", args)
		if seen[sh] {
			continue
		}
		seen[sh] = true
		s := Suggestion{Template: p.t, Tool: "edit", Args: args, Shown: sh, Prior: 1, Seen: 1}
		if touched[fp] {
			first = append(first, s)
		} else {
			rest = append(rest, s)
		}
	}
	out := append(first, rest...)
	if len(out) > max {
		out = out[:max]
	}
	return out, nil
}

// showEdit is an edit as offered: the file, and the old and new text.
func showEdit(args map[string]any) string {
	p, _ := args["filePath"].(string)
	o, _ := args["oldString"].(string)
	n, _ := args["newString"].(string)
	s := fmt.Sprintf("edit: %s: %q → %q", p, o, n)
	if ra, _ := args["replaceAll"].(bool); ra {
		s += " (all)"
	}
	return s
}
