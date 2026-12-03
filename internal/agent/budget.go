package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// budget limits how often the LLM tries to teach the library a kind of
// request it failed to teach before: after f failures in a row, the next
// 2^(f-1) requests of that kind are only done, not learned from. Kinds are
// matched to earlier failures by d1.
type budget struct {
	path    string
	Entries []budgetEntry `json:"entries"`
	matched int           // index of the entry this request matched, -1: none
}

type budgetEntry struct {
	Requests []string `json:"requests"`
	Fails    int      `json:"fails"`
	Skips    int      `json:"skips"` // requests skipped since the last attempt
}

func (a *Agent) budget() *budget {
	b := &budget{path: filepath.Join(a.Library, "_budget.json"), matched: -1}
	if data, err := os.ReadFile(b.path); err == nil {
		json.Unmarshal(data, b)
	}
	return b
}

// sameSteps asks d1 whether request is the kind of an earlier request:
// both named in the state, one concrete judgment (would the same steps
// answer both?). Probed 2026-12-02 on 11 pairs: true pairs 0.51-0.91,
// others 0.04-0.29; the earlier "same kind of task" wording gave unrelated
// chat questions 0.8-0.95 and skipped learning from nearly everything.
var sameSteps = map[string]any{"type": "noul",
	"instructions": "Would the same steps answer both `request` and `earlier_request`, with only a name or value changed in them?",
	"criteria": map[string]any{
		"true":  "the same commands on the same kind of file or program answer both",
		"false": "answering them needs different commands or looks at different things",
	}}

// sameStepsMin is the probability above which a request counts as an
// earlier failure's kind. A miss costs one learning attempt; a false match
// costs the library a procedure, so it errs toward trying.
const sameStepsMin = 0.7

// allow says whether to try learning from this request. One d1 request per
// earlier failure; the most likely match above sameStepsMin is the
// request's kind. why says what it matched, when it says no.
func (b *budget) allow(ctx context.Context, a *Agent, request string) (ok bool, why string) {
	best, p := -1, sameStepsMin
	for i, e := range b.Entries {
		ans, err := a.d1("lib:budget").Ask(ctx, map[string]any{"request": request, "earlier_request": e.Requests[0]}, map[string]any{"same": sameSteps})
		if err != nil {
			return true, ""
		}
		q, _ := ans.Raw["same"].(map[string]any)
		if f, _ := q["noul"].(float64); f >= p {
			best, p = i, f
		}
	}
	if best < 0 {
		return true, ""
	}
	b.matched = best
	e := &b.Entries[best]
	if e.Skips >= 1<<(e.Fails-1) {
		e.Skips = 0
		return true, ""
	}
	e.Skips++
	return false, fmt.Sprintf("not learning from this: it is like %q (%.2f), which failed to learn %d times; trying again after %d more like it", e.Requests[0], p, e.Fails, 1<<(e.Fails-1)-e.Skips+1)
}

// record notes how learning from this request went.
func (b *budget) record(request string, ok bool) {
	switch {
	case ok && b.matched >= 0:
		b.Entries = append(b.Entries[:b.matched], b.Entries[b.matched+1:]...)
	case !ok && b.matched >= 0:
		e := &b.Entries[b.matched]
		e.Fails++
		if len(e.Requests) < 6 {
			e.Requests = append(e.Requests, request)
		}
	case !ok:
		b.Entries = append(b.Entries, budgetEntry{Requests: []string{request}, Fails: 1})
	}
}

func (b *budget) save() error {
	data, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(b.path, data, 0o644)
}
