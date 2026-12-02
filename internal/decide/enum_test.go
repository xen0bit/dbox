package decide

import (
	"context"
	"testing"

	"github.com/xen0bit/dbox/internal/d1/prompt"
)

func TestLinePieces(t *testing.T) {
	ps := linePieces(`KEEP_DAYS=7 # keep "old backups"`, false, 250)
	want := map[string]bool{"KEEP_DAYS": true, "7": true, "old backups": true, `KEEP_DAYS=7 # keep "old backups"`: true}
	for _, p := range ps {
		delete(want, p)
	}
	if len(want) > 0 {
		t.Errorf("missing pieces %v in %q", want, ps)
	}
	if n := linePieces("port = 8443, retries 3", true, 250); len(n) != 2 {
		t.Errorf("numbers: %q", n)
	}
}

// fake answers every choice with its first option (sorted), noul 0.9.
type fake struct{ asked []map[string]any }

func (f *fake) Ask(_ context.Context, _ any, qs map[string]any) (*Answers, error) {
	out := map[string]any{}
	for id, q := range qs {
		f.asked = append(f.asked, q.(map[string]any))
		m := q.(map[string]any)
		switch m["type"] {
		case "choice":
			crit := m["criteria"].(map[string]any)
			keys := sortedIDs(crit)
			// prefer anything but "none"
			best := keys[0]
			if _, ok := crit["KEEP_DAYS=7"]; ok {
				best = "KEEP_DAYS=7"
			}
			if _, ok := crit["7"]; ok {
				best = "7"
			}
			ps := map[string]any{}
			for _, k := range keys {
				ps[k] = 0.0
			}
			ps[best] = 1.0
			out[id] = map[string]any{"type": "choice", "choice": best, "probabilities": ps}
		default:
			out[id] = map[string]any{"type": "noul", "noul": 0.9}
		}
	}
	return &Answers{Raw: out}, nil
}

func TestEnumRead(t *testing.T) {
	f := &fake{}
	e := &Enum{Inner: f}
	state := prompt.Object{{Key: "task", Value: "set it"}, {Key: "output", Value: "SRC=x\nKEEP_DAYS=7"}}
	a, err := e.Ask(context.Background(), state, map[string]any{
		"v":  map[string]any{"type": "text", "instructions": "Which value?"},
		"ok": map[string]any{"type": "noul", "instructions": "ok?"},
	})
	if err != nil {
		t.Fatal(err)
	}
	v := a.Raw["v"].(map[string]any)
	if v["text"] != "7" || v["path"] != "output" || v["found"].(float64) != 1 {
		t.Errorf("read: %v", v)
	}
	if a.Raw["ok"].(map[string]any)["noul"] != 0.9 {
		t.Errorf("noul not passed through: %v", a.Raw["ok"])
	}
}
