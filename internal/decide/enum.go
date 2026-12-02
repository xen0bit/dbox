package decide

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/xen0bit/dbox/internal/d1/prompt"
)

// Enum answers span reads (text, number, date) with choices: code lists the
// candidate pieces of the state and the model picks one. A read becomes two
// choices (which line of the state, then which piece of that line) plus a
// "none" option whose probability stands in for d1's found. Choice, noul and
// score questions pass through to Inner in one request.
//
// It lets a choice-only backend (llama.cpp's /v1/systemone) run the agent,
// and, wrapped around the in-process d1, it measures what the rewrite itself
// costs or gains against native span pointers.
type Enum struct {
	Inner      Model
	MaxOptions int // 0 = 250
	// Calls counts inner requests (for cost reports).
	Calls int
}

const noneKey = "(none of these)"

func (e *Enum) max() int {
	if e.MaxOptions > 0 {
		return e.MaxOptions
	}
	return 250
}

func (e *Enum) Ask(ctx context.Context, state any, questions map[string]any) (*Answers, error) {
	native := map[string]any{}
	spans := map[string]map[string]any{}
	for id, q := range questions {
		m, _ := q.(map[string]any)
		switch m["type"] {
		case "text", "number", "date":
			spans[id] = m
		default:
			native[id] = q
		}
	}
	out := &Answers{Raw: map[string]any{}}
	if len(native) > 0 {
		a, err := e.Inner.Ask(ctx, state, native)
		e.Calls++
		if err != nil {
			return nil, err
		}
		for k, v := range a.Raw {
			out.Raw[k] = v
		}
		out.InputTokens += a.InputTokens
		out.Seconds += a.Seconds
	}
	for _, id := range sortedIDs(spans) {
		a, err := e.read(ctx, state, spans[id], out)
		if err != nil {
			return nil, fmt.Errorf("enum %s: %w", id, err)
		}
		out.Raw[id] = a
	}
	return out, nil
}

type leafLine struct {
	path string // top-level state key
	text string
}

// read runs one span read as line choice then piece choice.
func (e *Enum) read(ctx context.Context, state any, q map[string]any, acc *Answers) (map[string]any, error) {
	typ := q["type"].(string)
	instr := fmt.Sprint(q["instructions"])
	lines := stateLines(state)
	if typ == "number" {
		var keep []leafLine
		for _, l := range lines {
			if numRe.MatchString(l.text) {
				keep = append(keep, l)
			}
		}
		lines = keep
	}
	absent := map[string]any{"type": typ, "found": 0.0, "span_prob": 0.0, typ: nil}
	if len(lines) == 0 {
		return absent, nil
	}
	ask := func(question string, opts []string) (string, float64, map[string]float64, error) {
		crit := map[string]any{}
		for _, o := range opts {
			crit[o] = nil
		}
		a, err := e.Inner.Ask(ctx, state, map[string]any{"q": map[string]any{"type": "choice", "instructions": question, "criteria": crit}})
		e.Calls++
		if err != nil {
			return "", 0, nil, err
		}
		acc.InputTokens += a.InputTokens
		acc.Seconds += a.Seconds
		ans, _ := a.Raw["q"].(map[string]any)
		ps := map[string]float64{}
		if m, ok := ans["probabilities"].(map[string]any); ok {
			for k, v := range m {
				ps[k], _ = v.(float64)
			}
		}
		best, bp := "", -1.0
		for k, p := range ps {
			if p > bp {
				best, bp = k, p
			}
		}
		return best, bp, ps, nil
	}

	// Stage 1: the line. Keys are the line texts themselves (truncated and
	// made unique), so the model reads them as the options.
	keyOf := map[string]leafLine{}
	var keys []string
	for _, l := range lines {
		k := optKey(l.text, keyOf)
		keyOf[k] = l
		keys = append(keys, k)
	}
	pFound := 1.0
	var line leafLine
	p1 := 1.0
	q1 := "Which line of the state holds the answer to this question: " + instr
	if len(keys)+1 > e.max() {
		// coarse first: blocks of lines
		blocks, bkeys := blockOptions(keys, e.max()-1)
		ch, p, ps, err := ask("Which block of lines holds the answer to this question: "+instr, append(bkeys, noneKey))
		if err != nil {
			return nil, err
		}
		pFound = 1 - ps[noneKey]
		if ch == noneKey {
			return withFound(absent, pFound), nil
		}
		p1 = p
		keys = blocks[ch]
	}
	ch, p, ps, err := ask(q1, append(append([]string{}, keys...), noneKey))
	if err != nil {
		return nil, err
	}
	if pFound == 1.0 {
		pFound = 1 - ps[noneKey]
	}
	if ch == noneKey {
		return withFound(absent, pFound), nil
	}
	p1 *= p
	line = keyOf[ch]

	// Stage 2: the piece of the line.
	pieces := linePieces(line.text, typ == "number", e.max())
	value, p2 := line.text, 1.0
	if len(pieces) > 1 {
		ch, p, _, err := ask(q1+"\nIt is in the line `"+trunc(line.text, 300)+"`. Which exact piece of that line is the answer?", pieces)
		if err != nil {
			return nil, err
		}
		value, p2 = ch, p
	} else if len(pieces) == 1 {
		value = pieces[0]
	}
	a := map[string]any{"type": typ, "found": pFound, "span_prob": p1 * p2, "path": line.path}
	if typ == "number" {
		f, err := strconv.ParseFloat(strings.ReplaceAll(numRe.FindString(value), ",", ""), 64)
		if err != nil {
			return withFound(absent, pFound), nil
		}
		a["number"] = f
	} else {
		a[typ] = value
	}
	return a, nil
}

func withFound(a map[string]any, f float64) map[string]any {
	a["found"] = f
	return a
}

var numRe = regexp.MustCompile(`-?\d[\d,]*(\.\d+)?`)

func optKey(text string, used map[string]leafLine) string {
	k := trunc(text, 200)
	for i := 2; ; i++ {
		if _, ok := used[k]; !ok {
			return k
		}
		k = fmt.Sprintf("%s (%d)", trunc(text, 190), i)
	}
}

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// blockOptions groups keys into at most n blocks named by their first and
// last line.
func blockOptions(keys []string, n int) (map[string][]string, []string) {
	size := (len(keys) + n - 1) / n
	out := map[string][]string{}
	var names []string
	for i := 0; i < len(keys); i += size {
		j := min(i+size, len(keys))
		name := fmt.Sprintf("lines %d-%d: %s ⏎ … ⏎ %s", i+1, j, trunc(keys[i], 60), trunc(keys[j-1], 60))
		out[name] = keys[i:j]
		names = append(names, name)
	}
	return out, names
}

// stateLines lists every non-empty line of every string in the state, in
// order, deduplicated by text (first occurrence wins).
func stateLines(state any) []leafLine {
	var out []leafLine
	seen := map[string]bool{}
	var walk func(top string, v any)
	walk = func(top string, v any) {
		switch x := v.(type) {
		case string:
			for _, l := range strings.Split(x, "\n") {
				t := strings.TrimSpace(l)
				if t == "" || seen[t] {
					continue
				}
				seen[t] = true
				out = append(out, leafLine{top, t})
			}
		case prompt.Object:
			for _, m := range x {
				t := top
				if t == "" {
					t = m.Key
				}
				walk(t, m.Value)
			}
		case map[string]any:
			for _, k := range sortedIDs(x) {
				t := top
				if t == "" {
					t = k
				}
				walk(t, x[k])
			}
		case []any:
			for _, e := range x {
				walk(top, e)
			}
		case nil, bool:
		default:
			walk(top, fmt.Sprint(x))
		}
	}
	walk("", normalize(state))
	return out
}

var (
	quotedRe = regexp.MustCompile("\"[^\"]*\"|'[^']*'|`[^`]*`")
	atomRe   = regexp.MustCompile(`[^\s=:,;()\[\]{}<>"'` + "`" + `]+`)
)

// linePieces lists the candidate answers inside one line: the line, its
// whitespace-separated runs of words, quoted strings with and without their
// quotes, and the atoms between punctuation. Numbers only, for number reads.
func linePieces(line string, numbers bool, max int) []string {
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] || len(out) >= max {
			return
		}
		if numbers && !numRe.MatchString(s) {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	if numbers {
		for _, m := range numRe.FindAllString(line, -1) {
			add(m)
		}
		return out
	}
	words := strings.Fields(line)
	// short pieces first: they are what most reads want
	for _, a := range atomRe.FindAllString(line, -1) {
		add(a)
	}
	for _, q := range quotedRe.FindAllString(line, -1) {
		add(q[1 : len(q)-1])
		add(q)
	}
	for _, w := range words {
		add(strings.TrimRight(w, ".,;:"))
		add(w)
	}
	for n := 2; n <= len(words); n++ {
		for i := 0; i+n <= len(words); i++ {
			add(strings.Join(words[i:i+n], " "))
		}
	}
	add(line)
	// the whole line must stay an option even when the cap was reached
	if !seen[strings.TrimSpace(line)] && len(out) > 0 {
		out[len(out)-1] = strings.TrimSpace(line)
	}
	return out
}

func sortedIDs[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// Split sends span reads to Spans and everything else to Native, so a
// bigger choice model can be paired with d1-2B's native span pointers.
type Split struct {
	Native, Spans Model
}

func (s *Split) Ask(ctx context.Context, state any, questions map[string]any) (*Answers, error) {
	nat, sp := map[string]any{}, map[string]any{}
	for id, q := range questions {
		m, _ := q.(map[string]any)
		switch m["type"] {
		case "text", "number", "date":
			sp[id] = q
		default:
			nat[id] = q
		}
	}
	out := &Answers{Raw: map[string]any{}}
	for _, part := range []struct {
		m  Model
		qs map[string]any
	}{{s.Native, nat}, {s.Spans, sp}} {
		if len(part.qs) == 0 {
			continue
		}
		a, err := part.m.Ask(ctx, state, part.qs)
		if err != nil {
			return nil, err
		}
		for k, v := range a.Raw {
			out.Raw[k] = v
		}
		out.InputTokens += a.InputTokens
		out.Seconds += a.Seconds
	}
	return out, nil
}
