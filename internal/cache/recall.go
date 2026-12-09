package cache

import (
	"context"
	"encoding/json"
	"regexp"
	"sort"
	"strings"
)

// Recall offers this project's earlier commands whose values the context
// names: an id, file or symbol in the request, the last output or the last
// calls. The transition graph finds what usually comes next; recall finds
// the exact earlier command the moment points at, wherever it was in the
// graph.
func (d *DB) Recall(ctx context.Context, st State, k int) ([]Suggestion, error) {
	if k <= 0 {
		return nil, nil
	}
	rows, err := d.db.QueryContext(ctx, `SELECT t.id, t.family, t.shape, i.vals, i.seen FROM instance i JOIN template t ON t.id = i.template
		WHERE t.tool = 'bash' ORDER BY i.last_used DESC, i.id DESC LIMIT 400`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	words := contextWords(st)
	type scored struct {
		s     Suggestion
		score float64
	}
	var all []scored
	rank := 0
	for rows.Next() {
		var t Template
		var vs string
		var seen int
		if err := rows.Scan(&t.ID, &t.Family, &t.Shape, &vs, &seen); err != nil {
			return nil, err
		}
		t.Tool = "bash"
		rank++
		if !Offerable(t.Tool, t.Family) {
			continue // exploration and one-off commands are not offered
		}
		var vals []string
		if json.Unmarshal([]byte(vs), &vals) != nil {
			continue
		}
		// the share of the call's value words the context names
		var n, hit int
		for _, v := range vals {
			for _, w := range splitWords(v) {
				n++
				if words[w] {
					hit++
				}
			}
		}
		if hit == 0 {
			continue // nothing in the moment points at it
		}
		score := float64(hit)/float64(n) + 0.05*float64(min(seen, 5)) - 0.001*float64(rank)
		args := ArgsOf("bash", t.Shape, vals)
		all = append(all, scored{Suggestion{Template: t, Tool: "bash", Args: args, Shown: Show("bash", args), Prior: score, Seen: seen}, score})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].score > all[j].score })
	var out []Suggestion
	for _, x := range all {
		if len(out) == k {
			break
		}
		out = append(out, x.s)
	}
	return out, nil
}

var valueWordRe = regexp.MustCompile(`[A-Za-z0-9_][A-Za-z0-9_.\-/]*[A-Za-z0-9_]`)

// splitWords are the words of a value worth matching: 3+ characters, not
// shell noise, with a path's parts as words too.
func splitWords(s string) []string {
	var out []string
	for _, w := range valueWordRe.FindAllString(s, -1) {
		w = strings.ToLower(w)
		if len(w) >= 3 && !stop[w] {
			out = append(out, w)
		}
		if strings.Contains(w, "/") {
			for _, p := range strings.Split(w, "/") {
				if len(p) >= 3 && !stop[p] {
					out = append(out, p)
				}
			}
		}
	}
	return out
}

// contextWords are the words of the moment: the request, the last output,
// the last calls.
func contextWords(st State) map[string]bool {
	ws := map[string]bool{}
	add := func(s string) {
		for _, w := range splitWords(s) {
			ws[w] = true
		}
	}
	add(st.Request)
	if n := len(st.Steps); n > 0 {
		add(clipText(st.Steps[n-1].Out, 4000))
		for _, s := range st.Steps[max(0, n-3):] {
			for _, v := range s.Call.Values {
				add(v)
			}
		}
	}
	return ws
}

// Merge puts recalled calls before the others, without repeats.
func Merge(first, rest []Suggestion, max int) []Suggestion {
	seen := map[string]bool{}
	var out []Suggestion
	for _, l := range [][]Suggestion{first, rest} {
		for _, s := range l {
			if seen[s.Shown] || len(out) == max {
				continue
			}
			seen[s.Shown] = true
			out = append(out, s)
		}
	}
	return out
}
