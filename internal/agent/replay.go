package agent

import (
	"context"
	"sort"

	"github.com/xen0bit/dbox/internal/lib"
)

// trial is a procedure walked on the project as it was before the turn.
type trial struct {
	lib.Result
	changed map[string]string // path -> contents after the walk, for each file the walk changed
}

// tryOn walks p for request on the project as it was before the turn,
// with the same tools as a real walk, notes what the walk changed, and
// puts the project back as it was after the turn.
func (a *Agent) tryOn(ctx context.Context, t *turn, p *lib.Procedure, request, role string) (trial, error) {
	after := a.W.Snapshot()
	if err := a.W.Restore(ctx, t.snap); err != nil {
		return trial{}, err
	}
	r, werr := lib.Walk(ctx, p, request, a.d1(role), a.tools)
	tr := trial{Result: r, changed: map[string]string{}}
	for _, path := range a.W.ChangedSince(t.snap) {
		b, _ := a.W.ReadFile(path)
		tr.changed[path] = string(b)
	}
	if err := a.W.Restore(ctx, after); err != nil {
		return trial{}, err
	}
	return tr, werr
}

// turnChanged is what the turn changed: path -> contents now.
func (a *Agent) turnChanged(t *turn) map[string]string {
	out := map[string]string{}
	for _, path := range a.W.ChangedSince(t.snap) {
		b, _ := a.W.ReadFile(path)
		out[path] = string(b)
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}
