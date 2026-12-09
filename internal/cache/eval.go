package cache

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/xen0bit/dbox/internal/decide"
)

// Eval replays held-out sessions of a corpus: before each call, what would
// the cache have offered, and was the call among it? Each project
// directory gets its own library (attached to the seed), which learns the
// session's calls as they happen, as dbox's would.
type EvalStats struct {
	Sessions, Calls int // bash calls (what the cache offers from templates)
	Other           int // read, edit and write calls
	Template        int // the call's template was a candidate
	Concrete        int // the exact call was among the concrete calls
	Editable        int // a concrete call of its template differed in one value
	Ranked          int // calls d1 ranked
	Top1, Top3      int // the exact call was d1's first / in its first three
	Top3Edit        int // ... or one value away from one of them
	Offered         int // d1's "any" was at least MinAny
	OfferedHit      int // ... and the call was in the three offered
	D1              time.Duration
	Candidates      time.Duration      // code: candidates and concrete calls
	Options         int                // concrete calls d1 chose among, summed
	ByTool          map[string]*[3]int // calls, template hits, exact hits
	Repeat          int                // the exact call was made before in this project (the ceiling)
	RepeatTurn      int                // ... earlier in the same session
}

// EvalOptions are an evaluation's settings.
type EvalOptions struct {
	Seed     string       // seed library ("": none)
	Model    decide.Model // nil: no ranking
	Sessions int          // held-out sessions to replay (0: all)
	RankMax  int          // calls to rank with d1 (0: all)
	Dir      string       // where the per-project libraries go
	Opts     Options
	Log      func(string, ...any)
	Misses   io.Writer // near misses are written here
	Recall   int       // earlier project commands the context points at, offered too
	Warm     bool      // the other sessions of a project, as they come, teach its library too
}

// Eval runs it.
func Eval(ctx context.Context, src *Source, o EvalOptions) (EvalStats, error) {
	var es EvalStats
	libs := map[string]*DB{}
	defer func() {
		for _, d := range libs {
			d.Close()
		}
	}()
	lib := func(dir string) (*DB, error) {
		if d := libs[dir]; d != nil {
			return d, nil
		}
		h := fnv.New64a()
		h.Write([]byte(dir))
		p := filepath.Join(o.Dir, fmt.Sprintf("%x.db", h.Sum64()))
		os.Remove(p)
		d, err := Open(p, o.Seed)
		if err != nil {
			return nil, err
		}
		libs[dir] = d
		return d, nil
	}
	var st State
	var sess string
	var prev int64
	var wsess string
	var wprev int64
	done := false
	err := src.Each(ctx, func(e Event) error {
		if done {
			return nil
		}
		if !Held(e.Session) {
			if !o.Warm {
				return nil
			}
			// an earlier session in the project (ids are time-ordered):
			// learned, not scored
			if e.Session != wsess {
				wsess, wprev = e.Session, 0
			}
			if e.Request != "" {
				wprev = 0
				return nil
			}
			tool := ToolName(e.Tool)
			if tool == "" || !e.OK {
				return nil
			}
			c, ok := Generalize(tool, e.Args, e.Dir)
			if !ok {
				return nil
			}
			d, err := lib(e.Dir)
			if err != nil {
				return err
			}
			id, err := d.Observe(ctx, c, e.Args, wprev)
			wprev = id
			return err
		}
		if e.Session != sess {
			if o.Sessions > 0 && es.Sessions == o.Sessions {
				done = true
				return nil
			}
			sess, st, prev = e.Session, State{}, 0
			es.Sessions++
			if o.Log != nil && es.Sessions%20 == 0 {
				o.Log("%d sessions, %d calls: template %.2f concrete %.2f top3 %.2f\n", es.Sessions, es.Calls,
					frac(es.Template, es.Calls), frac(es.Concrete, es.Calls), frac(es.Top3, es.Ranked))
			}
		}
		if e.Request != "" {
			st, prev = State{Request: e.Request, Dir: e.Dir}, 0
			return nil
		}
		tool := ToolName(e.Tool)
		if tool == "" || !e.OK {
			return nil
		}
		c, ok := Generalize(tool, e.Args, e.Dir)
		if !ok {
			return nil
		}
		d, err := lib(e.Dir)
		if err != nil {
			return err
		}
		args := ArgsOf(c.Tool, c.Shape, c.Values)
		if c.Tool != "bash" {
			es.Other++ // reads are not offered; edits need the files as they were
		} else {
			es.Calls++
			t0 := time.Now()
			cs, err := d.Candidates(ctx, st, o.Opts)
			if err != nil {
				return err
			}
			sugs, err := d.Concrete(ctx, st, cs, o.Opts)
			if err != nil {
				return err
			}
			if o.Recall > 0 {
				rec, err := d.Recall(ctx, st, o.Recall)
				if err != nil {
					return err
				}
				sugs = Merge(rec, sugs, o.Opts.withDefaults().Options+o.Recall)
			}
			es.Candidates += time.Since(t0)
			want := Show(c.Tool, args)
			var n int
			vb, _ := json.Marshal(c.Values)
			d.db.QueryRowContext(ctx, `SELECT count(*) FROM instance i JOIN template t ON t.id = i.template
				WHERE t.tool = ? AND t.family = ? AND t.shape = ? AND i.vals = ?`, c.Tool, c.Family, c.Shape, string(vb)).Scan(&n)
			if n > 0 {
				es.Repeat++
				for _, x := range st.Steps {
					if Show(x.Tool, x.Args) == want {
						es.RepeatTurn++
						break
					}
				}
			}
			for _, x := range cs {
				if x.t.Tool == c.Tool && x.t.Family == c.Family && x.t.Shape == c.Shape {
					es.Template++
					break
				}
			}
			hit, near := match(sugs, want, c)
			if n > 0 && !hit && o.Misses != nil {
				var got []string
				for _, x := range sugs {
					if x.Template.Shape == c.Shape && x.Template.Family == c.Family {
						got = append(got, x.Shown)
					}
				}
				named := 0
				ws := contextWords(st)
				for _, v := range c.Values {
					for _, w := range splitWords(v) {
						if ws[w] {
							named++
						}
					}
				}
				fmt.Fprintf(o.Misses, "NAMED %d\n", named)
				fmt.Fprintf(o.Misses, "REPEAT %s\n  SAME TEMPLATE OFFERED %q\n  REQ %s\n  AFTER %d calls\n\n", want, got, clipText(st.Request, 120), len(st.Steps))
			}
			if es.ByTool == nil {
				es.ByTool = map[string]*[3]int{}
			}
			k := c.Family
			bt := es.ByTool[k]
			if bt == nil {
				bt = &[3]int{}
				es.ByTool[k] = bt
			}
			bt[0]++
			for _, x := range cs {
				if x.t.Tool == c.Tool && x.t.Family == c.Family && x.t.Shape == c.Shape {
					bt[1]++
					break
				}
			}
			if hit {
				bt[2]++
			}
			if hit {
				es.Concrete++
			} else if o.Misses != nil && near && n == 0 {
				var got []string
				for _, x := range sugs {
					if x.Template.Shape == c.Shape && x.Template.Family == c.Family {
						got = append(got, x.Shown)
					}
				}
				last := ""
				if n := len(st.Steps); n > 0 {
					last = Show(st.Steps[n-1].Tool, st.Steps[n-1].Args) + "\n    out: " + clipText(st.Steps[n-1].Out, 300)
				}
				fmt.Fprintf(o.Misses, "WANT %s\n  GOT %q\n  REQ %s\n  LAST %s\n\n", want, got, clipText(st.Request, 150), last)
			}
			if hit || near {
				es.Editable++
			}
			if o.Model != nil && (o.RankMax == 0 || es.Ranked < o.RankMax) && len(sugs) > 0 {
				ranked, pAny, dt, err := Rank(ctx, o.Model, st, sugs)
				if err != nil {
					return err
				}
				es.Ranked++
				es.D1 += dt
				es.Options += len(sugs)
				show := o.Opts.withDefaults().Show
				if ranked[0].Shown == want {
					es.Top1++
				}
				top := ranked[:min(show, len(ranked))]
				h3, n3 := match(top, want, c)
				if h3 {
					es.Top3++
				}
				if h3 || n3 {
					es.Top3Edit++
				}
				if pAny >= o.Opts.withDefaults().MinAny {
					es.Offered++
					if h3 {
						es.OfferedHit++
					}
				}
			}
		}
		id, err := d.Observe(ctx, c, e.Args, prev)
		if err != nil {
			return err
		}
		prev = id
		st.Steps = append(st.Steps, Step{Tool: c.Tool, Args: args, Out: e.Out, Template: id, Call: c})
		return nil
	})
	return es, err
}

// match: want is among sugs, or one of them is its template with one
// value different.
func match(sugs []Suggestion, want string, c Call) (hit, near bool) {
	for _, s := range sugs {
		if s.Shown == want {
			return true, true
		}
		if s.Template.Tool == c.Tool && s.Template.Family == c.Family && s.Template.Shape == c.Shape {
			if vs := valuesOf(s); len(vs) == len(c.Values) {
				diff := 0
				for i := range vs {
					if vs[i] != c.Values[i] {
						diff++
					}
				}
				if diff <= 1 {
					near = true
				}
			}
		}
	}
	return false, near
}

// valuesOf recovers a suggestion's hole values.
func valuesOf(s Suggestion) []string {
	c, ok := Generalize(s.Tool, s.Args, "")
	if !ok {
		return nil
	}
	return c.Values
}

func frac(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b)
}

// Report is the stats as text.
func (es EvalStats) Report() string {
	s := fmt.Sprintf("sessions %d, bash calls %d (%d read/edit/write not counted)\n", es.Sessions, es.Calls, es.Other)
	s += fmt.Sprintf("  made before in this project    %5.1f%%   (earlier in the same request: %.1f%%)\n", 100*frac(es.Repeat, es.Calls), 100*frac(es.RepeatTurn, es.Calls))
	s += fmt.Sprintf("  template among candidates      %5.1f%%\n", 100*frac(es.Template, es.Calls))
	s += fmt.Sprintf("  exact call among concrete      %5.1f%%   (one value off: %.1f%%)\n", 100*frac(es.Concrete, es.Calls), 100*frac(es.Editable, es.Calls))
	s += fmt.Sprintf("  code time per call             %5.1fms\n", float64(es.Candidates.Microseconds())/1000/float64(max(es.Calls, 1)))
	type kv struct {
		k string
		v *[3]int
	}
	var ks []kv
	for k, v := range es.ByTool {
		ks = append(ks, kv{k, v})
	}
	sort.Slice(ks, func(i, j int) bool { return ks[i].v[0] > ks[j].v[0] })
	for i, x := range ks {
		if i == 8 {
			break
		}
		s += fmt.Sprintf("    %-22s %5d calls  template %5.1f%%  exact %5.1f%%\n", x.k, x.v[0], 100*frac(x.v[1], x.v[0]), 100*frac(x.v[2], x.v[0]))
	}
	if es.Ranked > 0 {
		s += fmt.Sprintf("  d1 ranked %d calls (%.1f options each), %.0fms per call\n", es.Ranked, float64(es.Options)/float64(es.Ranked), float64(es.D1.Milliseconds())/float64(es.Ranked))
		s += fmt.Sprintf("  top1 %5.1f%%  top3 %5.1f%%  top3 or one value off %5.1f%%\n", 100*frac(es.Top1, es.Ranked), 100*frac(es.Top3, es.Ranked), 100*frac(es.Top3Edit, es.Ranked))
		s += fmt.Sprintf("  offered (any >= threshold) %5.1f%% of calls; when offered, right %5.1f%%\n", 100*frac(es.Offered, es.Ranked), 100*frac(es.OfferedHit, es.Offered))
	}
	return s
}
