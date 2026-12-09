package cache

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/xen0bit/dbox/internal/decide"
)

// Spans offers a small edit of the file just read: the line whose text the
// request names, with the new text left equal to the old so the LLM changes
// only the value with decision(id, old, new). Code finds the candidate
// lines from the request's words; d1 chooses when there is more than one.
// It is deliberately limited to requests that name a value (a number or a
// quoted string): those are the edits where copying the exact old text is
// the hard part and the new value is the point.
func (d *DB) Spans(ctx context.Context, m decide.Model, st State, read Reader, max int) ([]Suggestion, error) {
	if read == nil || max <= 0 || len(st.Steps) == 0 || !hasValue(st.Request) {
		return nil, nil
	}
	last := st.Steps[len(st.Steps)-1]
	if last.Tool != "read" {
		return nil, nil
	}
	fp, _ := last.Args["filePath"].(string)
	fp = relPath(fp, st.Dir)
	if fp == "" || strings.HasPrefix(fp, "../") {
		return nil, nil
	}
	b, err := read(fp)
	if err != nil || len(b) > 1<<20 {
		return nil, nil
	}
	words := requestWords(st.Request)
	if len(words) == 0 {
		return nil, nil
	}
	type cand struct {
		n    int
		text string
	}
	var cs []cand
	for i, line := range strings.Split(string(b), "\n") {
		text := strings.TrimRight(line, "\r")
		if strings.TrimSpace(text) == "" {
			continue
		}
		for _, w := range words {
			if strings.Contains(text, w) {
				cs = append(cs, cand{i + 1, text})
				break
			}
		}
		if len(cs) == 16 {
			break
		}
	}
	if len(cs) == 0 {
		return nil, nil
	}
	pick := cs[0]
	if len(cs) > 1 {
		if m == nil {
			return nil, nil
		}
		crit := map[string]any{}
		byKey := map[string]cand{}
		for _, c := range cs {
			k := fmt.Sprintf("L%d: %s", c.n, clipText(c.text, 180))
			crit[k] = nil
			byKey[k] = c
		}
		q := map[string]any{"line": map[string]any{
			"type":         "choice",
			"instructions": "Which line contains the text `request` asks to change?",
			"criteria":     crit,
		}}
		ans, err := m.Ask(ctx, map[string]any{"request": clipText(st.Request, 1200), "file": fp}, q)
		if err != nil {
			return nil, nil
		}
		top, best := "", 0.0
		if qm, ok := ans.Raw["line"].(map[string]any); ok {
			if ps, ok := qm["probabilities"].(map[string]any); ok {
				for k, v := range ps {
					p, _ := v.(float64)
					if p > best {
						top, best = k, p
					}
				}
			}
		}
		c, ok := byKey[top]
		if !ok || best < 0.5 {
			return nil, nil
		}
		pick = c
	}
	t, err := d.EditTemplate(ctx, fp)
	if err != nil {
		return nil, err
	}
	args := map[string]any{"filePath": fp, "oldString": pick.text, "newString": pick.text}
	return []Suggestion{{Template: t, Tool: "edit", Args: args, Shown: showEdit(args), Prior: 1.5, Seen: 1}}, nil
}

var reqNum = regexp.MustCompile(`\b\d+[A-Za-z]*\b`)

// hasValue: the request names a number or a quoted string, so it is a
// value edit rather than a free-form change.
func hasValue(req string) bool {
	return reqQuote.MatchString(req) || reqNum.MatchString(req)
}

// requestWords are the words of the request worth matching against a file
// line: quoted strings, identifiers, constants and numbers, plus ordinary
// words (pool, timeout) that name a setting.
func requestWords(req string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(w string) {
		w = strings.Trim(w, "'\"`")
		if len(w) < 2 || seen[w] {
			return
		}
		seen[w] = true
		out = append(out, w)
	}
	for _, m := range reqQuote.FindAllStringSubmatch(req, -1) {
		add(m[1])
	}
	for _, w := range reqIdent.FindAllString(req, -1) {
		lw := strings.ToLower(w)
		if stop[lw] || notTarget[lw] || len(w) < 3 {
			continue
		}
		add(w)
	}
	for _, w := range reqNum.FindAllString(req, -1) {
		add(w)
	}
	return out
}

var notTarget = map[string]bool{
	"change": true, "set": true, "update": true, "add": true, "remove": true, "delete": true,
	"create": true, "write": true, "make": true, "rename": true, "move": true, "fix": true,
	"replace": true, "edit": true, "modify": true, "please": true, "value": true, "new": true,
	"old": true, "current": true, "the": true, "and": true, "for": true, "this": true, "that": true,
	"what": true, "which": true, "where": true, "how": true, "now": true,
}
