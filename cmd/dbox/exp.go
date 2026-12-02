package main

import (
	"context"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/xen0bit/dbox/internal/d1/prompt"
	"github.com/xen0bit/dbox/internal/decide"
)

// Experiment E1: how should the decision model point at a line of a file?
// Each mode is an Addresser; all run on the same cases.

type locateCase struct {
	File string `yaml:"file"`
	Task string `yaml:"task"`
	Gold string `yaml:"gold"`

	lines []string
	gold  int // 1-based
}

type located struct {
	line  int
	conf  float64
	calls int
}

type addresser struct {
	name string
	run  func(ctx context.Context, d decide.Model, c *locateCase) (located, error)
}

func numbered(lines []string) string {
	w := len(fmt.Sprint(len(lines)))
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = fmt.Sprintf("%*d| %s", w, i+1, l)
	}
	return strings.Join(out, "\n")
}

func obj(kv ...any) prompt.Object {
	var o prompt.Object
	for i := 0; i+1 < len(kv); i += 2 {
		o = append(o, prompt.Member{Key: kv[i].(string), Value: kv[i+1]})
	}
	return o
}

func f64(m map[string]any, k string) float64 { v, _ := m[k].(float64); return v }

// lineOfText maps copied text back to the first line containing it.
func lineOfText(lines []string, text string) int {
	text = strings.TrimSpace(text)
	if text == "" {
		return 0
	}
	first := strings.TrimSpace(strings.SplitN(text, "\n", 2)[0])
	for i, l := range lines {
		if first != "" && strings.Contains(l, first) {
			return i + 1
		}
	}
	for i, l := range lines {
		if t := strings.TrimSpace(l); t != "" && strings.Contains(text, t) {
			return i + 1
		}
	}
	return 0
}

const locateAsk = "Which line of the file must be changed to do `task`?"

// choiceOverLines asks one choice whose options are lines [lo, hi).
func choiceOverLines(ctx context.Context, d decide.Model, c *locateCase, lo, hi int, withFile bool) (int, float64, error) {
	crit := map[string]any{}
	keys := map[string]int{}
	for i := lo; i < hi; i++ {
		t := strings.TrimSpace(c.lines[i])
		if t == "" {
			continue
		}
		k := fmt.Sprintf("line %d", i+1)
		crit[k] = t
		keys[k] = i + 1
	}
	if len(crit) == 0 {
		return 0, 0, nil
	}
	state := obj("task", c.Task, "file", filepath.Base(c.File))
	if withFile {
		state = obj("task", c.Task, "file", filepath.Base(c.File), "content", strings.Join(c.lines, "\n"))
	}
	a, err := d.Ask(ctx, state, map[string]any{"line": map[string]any{"type": "choice", "instructions": locateAsk, "criteria": crit}})
	if err != nil {
		return 0, 0, err
	}
	ans, _ := a.Raw["line"].(map[string]any)
	ch, _ := ans["choice"].(string)
	return keys[ch], f64(ans, "confidence"), nil
}

var addressers = []addresser{
	{"A text-span", func(ctx context.Context, d decide.Model, c *locateCase) (located, error) {
		a, err := d.Ask(ctx, obj("task", c.Task, "file", filepath.Base(c.File), "content", strings.Join(c.lines, "\n")),
			map[string]any{"line": map[string]any{"type": "text", "instructions": "Copy the one line of `content` that must be changed to do `task`."}})
		if err != nil {
			return located{}, err
		}
		ans, _ := a.Raw["line"].(map[string]any)
		t, _ := ans["text"].(string)
		return located{lineOfText(c.lines, t), f64(ans, "span_prob"), 1}, nil
	}},
	{"B number-read", func(ctx context.Context, d decide.Model, c *locateCase) (located, error) {
		a, err := d.Ask(ctx, obj("task", c.Task, "file", filepath.Base(c.File), "numbered", numbered(c.lines)),
			map[string]any{"line": map[string]any{"type": "number", "instructions": "`numbered` shows the file with each line's number before `|`. " + locateAsk + " Give its number."}})
		if err != nil {
			return located{}, err
		}
		ans, _ := a.Raw["line"].(map[string]any)
		return located{int(f64(ans, "number")), f64(ans, "span_prob"), 1}, nil
	}},
	{"B number-estimate", func(ctx context.Context, d decide.Model, c *locateCase) (located, error) {
		n := len(c.lines)
		step := math.Max(1, math.Ceil(float64(n-1)/127))
		hi := 1 + step*math.Ceil(float64(n-1)/step)
		a, err := d.Ask(ctx, obj("task", c.Task, "file", filepath.Base(c.File), "numbered", numbered(c.lines)),
			map[string]any{"line": map[string]any{"type": "number", "range": []any{1.0, hi}, "step": step,
				"instructions": "`numbered` shows the file with each line's number before `|`. " + locateAsk + " Give its number."}})
		if err != nil {
			return located{}, err
		}
		ans, _ := a.Raw["line"].(map[string]any)
		iv, _ := ans["interval"].([]any)
		conf := 0.0
		if len(iv) == 2 {
			w := iv[1].(float64) - iv[0].(float64)
			conf = 1 / (1 + w)
		}
		return located{int(math.Round(f64(ans, "number"))), conf, 1}, nil
	}},
	{"D choice-lines", func(ctx context.Context, d decide.Model, c *locateCase) (located, error) {
		if len(c.lines) > 250 {
			return located{}, nil // over the option cap: C covers it
		}
		l, p, err := choiceOverLines(ctx, d, c, 0, len(c.lines), false)
		return located{l, p, 1}, err
	}},
	{"C chunk8 x line", func(ctx context.Context, d decide.Model, c *locateCase) (located, error) {
		return chunked(ctx, d, c, 8)
	}},
	{"C chunk16 x line", func(ctx context.Context, d decide.Model, c *locateCase) (located, error) {
		return chunked(ctx, d, c, 16)
	}},
}

// chunked is the chunk-size x multiplier + remainder decomposition: a
// choice over chunks of k lines (the multiplier), then a choice over the
// lines inside the chosen chunk (the remainder). Past 250 chunks it would
// recurse; no case here needs it.
func chunked(ctx context.Context, d decide.Model, c *locateCase, k int) (located, error) {
	crit := map[string]any{}
	keys := map[string]int{}
	for lo := 0; lo < len(c.lines); lo += k {
		hi := min(lo+k, len(c.lines))
		var parts []string
		for _, l := range c.lines[lo:hi] {
			if t := strings.TrimSpace(l); t != "" {
				parts = append(parts, t)
			}
		}
		if len(parts) == 0 {
			continue
		}
		key := fmt.Sprintf("lines %d-%d", lo+1, hi)
		crit[key] = strings.Join(parts, " ⏎ ")
		keys[key] = lo
	}
	a, err := d.Ask(ctx, obj("task", c.Task, "file", filepath.Base(c.File)),
		map[string]any{"chunk": map[string]any{"type": "choice", "instructions": "Which block of the file contains the line that must be changed to do `task`?", "criteria": crit}})
	if err != nil {
		return located{}, err
	}
	ans, _ := a.Raw["chunk"].(map[string]any)
	ch, _ := ans["choice"].(string)
	p1 := f64(ans, "confidence")
	lo := keys[ch]
	l, p2, err := choiceOverLines(ctx, d, c, lo, min(lo+k, len(c.lines)), false)
	return located{l, p1 * p2, 2}, err
}

func init() {
	register("exp", "experiments: dbox exp locate [--cases FILE] [--modes substr,...]", func(ctx context.Context, args []string) error {
		if len(args) == 0 || args[0] != "locate" {
			return fmt.Errorf("usage: dbox exp locate")
		}
		fs := flag.NewFlagSet("exp locate", flag.ExitOnError)
		casesPath := fs.String("cases", "bench/exp/locate.yaml", "cases file")
		modes := fs.String("modes", "", "comma-separated substrings of mode names to run")
		verbose := fs.Bool("v", false, "print every case")
		fs.Parse(args[1:])
		b, err := os.ReadFile(*casesPath)
		if err != nil {
			return err
		}
		var spec struct {
			Cases []*locateCase `yaml:"cases"`
		}
		if err := yaml.Unmarshal(b, &spec); err != nil {
			return err
		}
		base := filepath.Dir(filepath.Dir(*casesPath))
		for _, c := range spec.Cases {
			raw, err := os.ReadFile(filepath.Join(base, c.File))
			if err != nil {
				return err
			}
			c.lines = strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
			for i, l := range c.lines {
				if strings.Contains(l, c.Gold) {
					if c.gold != 0 {
						return fmt.Errorf("%s: gold %q is on lines %d and %d", c.File, c.Gold, c.gold, i+1)
					}
					c.gold = i + 1
				}
			}
			if c.gold == 0 {
				return fmt.Errorf("%s: gold %q not found", c.File, c.Gold)
			}
		}
		d := &decide.D1{Opts: decide.Options()}
		if _, err := d.Open(ctx); err != nil {
			return err
		}
		// warm up
		d.Ask(ctx, "x", map[string]any{"q": map[string]any{"type": "noul", "instructions": "x?"}})
		fmt.Printf("%-20s %6s %6s %8s %8s %8s %7s\n", "mode", "exact", "±1", "conf✓", "conf✗", "AUROC", "ms")
		for _, m := range addressers {
			if *modes != "" {
				hit := false
				for _, s := range strings.Split(*modes, ",") {
					hit = hit || strings.Contains(m.name, s)
				}
				if !hit {
					continue
				}
			}
			var exact, near, n int
			var okConf, badConf []float64
			t := time.Now()
			for _, c := range spec.Cases {
				r, err := m.run(ctx, d, c)
				if err != nil {
					return fmt.Errorf("%s: %w", m.name, err)
				}
				if r.calls == 0 {
					continue
				}
				n++
				hit := r.line == c.gold
				if hit {
					exact++
					okConf = append(okConf, r.conf)
				} else {
					badConf = append(badConf, r.conf)
				}
				if abs(r.line-c.gold) <= 1 {
					near++
				}
				if *verbose {
					fmt.Printf("    %-18s %-40s gold %3d got %3d conf %.2f\n", m.name, trunc(c.Task, 40), c.gold, r.line, r.conf)
				}
			}
			fmt.Printf("%-20s %3d/%-2d %3d/%-2d %8.2f %8.2f %8.2f %7.0f\n", m.name, exact, n, near, n, mean(okConf), mean(badConf), auroc(okConf, badConf), float64(time.Since(t).Milliseconds())/float64(max(n, 1)))
		}
		return nil
	})
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

func mean(xs []float64) float64 {
	if len(xs) == 0 {
		return math.NaN()
	}
	s := 0.0
	for _, x := range xs {
		s += x
	}
	return s / float64(len(xs))
}

// auroc: probability a correct answer has higher confidence than a wrong one.
func auroc(pos, neg []float64) float64 {
	if len(pos) == 0 || len(neg) == 0 {
		return math.NaN()
	}
	sort.Float64s(neg)
	var s float64
	for _, p := range pos {
		for _, q := range neg {
			switch {
			case p > q:
				s++
			case p == q:
				s += 0.5
			}
		}
	}
	return s / float64(len(pos)*len(neg))
}

func trunc(s string, n int) string {
	if len(s) > n {
		return s[:n-1] + "…"
	}
	return s
}
