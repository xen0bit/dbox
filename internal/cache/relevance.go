package cache

import (
	"context"
	"fmt"
	"time"

	"github.com/xen0bit/dbox/internal/decide"
)

// Relevance asks d1, for each call, whether it is a step toward what the
// request asks, in one request (one noul per call, the call named in the
// question). It returns the probabilities, in the calls' order.
func Relevance(ctx context.Context, m decide.Model, st State, sugs []Suggestion) ([]float64, time.Duration, error) {
	if len(sugs) == 0 {
		return nil, 0, nil
	}
	start := time.Now()
	state := relevanceState(st)
	qs := map[string]any{}
	for i, s := range sugs {
		qs[fmt.Sprintf("q%d", i)] = map[string]any{"type": "noul",
			"instructions": relevanceQuestion + "\n\nTool call: " + clipText(asked(s), 400),
			"criteria":     relevanceCriteria}
	}
	ans, err := m.Ask(ctx, state, qs)
	if err != nil {
		return nil, 0, err
	}
	out := make([]float64, len(sugs))
	for i := range sugs {
		if a, ok := ans.Raw[fmt.Sprintf("q%d", i)].(map[string]any); ok {
			out[i], _ = a["noul"].(float64)
		}
	}
	return out, time.Since(start), nil
}

// The question, its criteria and its state, together for auditing.
const relevanceQuestion = "Is this tool call a step toward what the user asks for in `request`?"

var relevanceCriteria = map[string]any{
	"true": "Running the call now gets information the request needs, or makes a change the request asks for.",
	"false": "The call has nothing to do with the request; or the request is a greeting, or a question about the assistant itself, that needs no tool; " +
		"or `last_output` already shows the call's result.",
}

func relevanceState(st State) map[string]any {
	state := map[string]any{"request": clipText(st.Request, 1500)}
	if n := len(st.Steps); n > 0 {
		var calls []any
		for _, s := range st.Steps[max(0, n-4):] {
			calls = append(calls, clipText(Show(s.Tool, s.Args), 200))
		}
		state["calls_so_far"] = calls
		state["last_output"] = clipText(st.Steps[n-1].Out, 1500)
	}
	return state
}

// asked is a call as the question names it: a revision offer (an edit
// whose new text is still the old) as the change it stands for.
func asked(s Suggestion) string {
	if s.Tool == "edit" {
		o, _ := s.Args["oldString"].(string)
		n, _ := s.Args["newString"].(string)
		p, _ := s.Args["filePath"].(string)
		if o == n && o != "" {
			return fmt.Sprintf("edit: in %s, change %q to a new value", p, o)
		}
	}
	return s.Shown
}
