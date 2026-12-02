package sandbox

import (
	"fmt"
	"strings"
)

// UnifiedDiff renders a unified diff (3 lines of context) between old and new
// text for one path. created/deleted mark /dev/null sides.
func UnifiedDiff(path, old, new string, created, deleted bool) string {
	if old == new && !created && !deleted {
		return ""
	}
	a, b := splitLines(old), splitLines(new)
	from, to := "a/"+path, "b/"+path
	if created {
		from, a = "/dev/null", nil
	}
	if deleted {
		to, b = "/dev/null", nil
	}
	ops := diffLines(a, b)
	var out strings.Builder
	fmt.Fprintf(&out, "--- %s\n+++ %s\n", from, to)
	const ctx = 3
	// group ops into hunks
	i := 0
	for i < len(ops) {
		for i < len(ops) && ops[i].kind == ' ' {
			i++
		}
		if i >= len(ops) {
			break
		}
		start := max(i-ctx, 0)
		end := i
		for end < len(ops) {
			if ops[end].kind != ' ' {
				end++
				continue
			}
			run := end
			for run < len(ops) && ops[run].kind == ' ' {
				run++
			}
			if run >= len(ops) || run-end > 2*ctx {
				end = min(end+ctx, len(ops))
				break
			}
			end = run
		}
		h := ops[start:end]
		aStart, bStart := h[0].ai, h[0].bi
		var na, nb int
		for _, o := range h {
			if o.kind != '+' {
				na++
			}
			if o.kind != '-' {
				nb++
			}
		}
		fmt.Fprintf(&out, "@@ -%s +%s @@\n", rng(aStart, na), rng(bStart, nb))
		for _, o := range h {
			out.WriteByte(o.kind)
			out.WriteString(strings.TrimSuffix(o.text, "\n"))
			out.WriteByte('\n')
			if !strings.HasSuffix(o.text, "\n") {
				out.WriteString("\\ No newline at end of file\n")
			}
		}
		i = end
	}
	return out.String()
}

func rng(start, n int) string {
	if n == 0 {
		return fmt.Sprintf("%d,0", start)
	}
	if n == 1 {
		return fmt.Sprint(start + 1)
	}
	return fmt.Sprintf("%d,%d", start+1, n)
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	l := strings.SplitAfter(s, "\n")
	if l[len(l)-1] == "" {
		l = l[:len(l)-1]
	}
	return l
}

type lineOp struct {
	kind   byte // ' ', '-', '+'
	text   string
	ai, bi int // index in a / b where this op sits
}

// diffLines is an LCS line diff; past a size bound it degrades to replacing
// the differing middle wholesale, which is still a correct diff.
func diffLines(a, b []string) []lineOp {
	// trim common prefix/suffix
	p := 0
	for p < len(a) && p < len(b) && a[p] == b[p] {
		p++
	}
	s := 0
	for s < len(a)-p && s < len(b)-p && a[len(a)-1-s] == b[len(b)-1-s] {
		s++
	}
	var ops []lineOp
	for i := 0; i < p; i++ {
		ops = append(ops, lineOp{' ', a[i], i, i})
	}
	am, bm := a[p:len(a)-s], b[p:len(b)-s]
	if len(am)*len(bm) > 4_000_000 {
		for i, l := range am {
			ops = append(ops, lineOp{'-', l, p + i, p})
		}
		for j, l := range bm {
			ops = append(ops, lineOp{'+', l, p + len(am), p + j})
		}
	} else {
		n, m := len(am), len(bm)
		dp := make([][]int32, n+1)
		for i := range dp {
			dp[i] = make([]int32, m+1)
		}
		for i := n - 1; i >= 0; i-- {
			for j := m - 1; j >= 0; j-- {
				if am[i] == bm[j] {
					dp[i][j] = dp[i+1][j+1] + 1
				} else {
					dp[i][j] = max(dp[i+1][j], dp[i][j+1])
				}
			}
		}
		i, j := 0, 0
		for i < n || j < m {
			switch {
			case i < n && j < m && am[i] == bm[j]:
				ops = append(ops, lineOp{' ', am[i], p + i, p + j})
				i++
				j++
			case i < n && (j == m || dp[i+1][j] >= dp[i][j+1]):
				ops = append(ops, lineOp{'-', am[i], p + i, p + j})
				i++
			default:
				ops = append(ops, lineOp{'+', bm[j], p + i, p + j})
				j++
			}
		}
	}
	for k := 0; k < s; k++ {
		ai, bi := len(a)-s+k, len(b)-s+k
		ops = append(ops, lineOp{' ', a[ai], ai, bi})
	}
	return ops
}
