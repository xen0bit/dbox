package agent

import (
	"context"
	"regexp"
	"strings"
	"time"
)

// A turn has one policy: what the user asked for, and therefore which
// actions make sense. The code classifies the clear cases; d1 decides the
// ambiguous ones ("continue", "more features", "use the tools"). The policy
// sets the step budget, whether the cache runs, and whether edits are
// allowed. It is a turn-level decision, not a per-call veto: a blocked edit
// ends the turn with a report instead of inviting the model to retry.
type policy int

const (
	// The zero value is the full loop, so a bare turn (tests, the eval)
	// behaves as before.
	policyChange  policy = iota // change or create files, then verify
	policyInspect               // read, list, search or run read-only commands
	policyRun                   // run a command or the tests and report
	policyAnswer                // chat or a question that needs no project tool
)

func (p policy) String() string {
	switch p {
	case policyAnswer:
		return "answer"
	case policyInspect:
		return "inspect"
	case policyRun:
		return "run"
	default:
		return "change"
	}
}

func (p policy) readOnly() bool { return p != policyChange }

// stepLimit caps a turn. A read-only request should not run the LLM into a
// 40-step exploration; a change may need the full budget.
func (p policy) stepLimit(n int) int {
	if n <= 0 {
		return n // negative: no limit
	}
	switch p {
	case policyAnswer:
		return 1
	case policyInspect, policyRun:
		return min(n, 12)
	}
	return n
}

// codePolicy classifies a request without a model. sure is false when the
// request has no clear verb or question, so d1 may decide.
func codePolicy(req string) (p policy, sure bool) {
	if changeRe.MatchString(req) {
		return policyChange, true
	}
	if asksToRun(req) {
		if questionRe.MatchString(req) {
			return policyInspect, true
		}
		return policyRun, true
	}
	if readOnlyRequest(req) {
		if projectRe.MatchString(req) || constantRe.MatchString(req) || pathHintRe.MatchString(req) {
			return policyInspect, true
		}
		return policyAnswer, true
	}
	if chatRe.MatchString(req) {
		return policyAnswer, true
	}
	return policyChange, false
}

var (
	// projectRe is a request about the codebase rather than about the
	// assistant: files, symbols, constants, paths or code nouns.
	projectRe = regexp.MustCompile(`(?i)(\b(files?|code|tests?|functions?|class|method|value|line|repo|project|build|error|bug|config|readme|directory|folder|src|package|module|import|store|inventory|parser|report|main|server|database|db|table|column|field|setting)\b|\b\w+_\w+\b|\.(py|go|js|ts|tsx|json|toml|ya?ml|ini|csv|md|sql|sh|rs|java|rb)\b|/)`)

	// constantRe is case-sensitive: MAX_ITEMS or DEBUG, not every word.
	constantRe = regexp.MustCompile(`\b[A-Z][A-Z0-9_]{2,}\b`)

	// pathHintRe is "what is in nothere?" or "what is in the root /":
	// a lookup of something in the project.
	pathHintRe = regexp.MustCompile(`(?i)\b(in|inside|under|at|from)\s+[\w./-]+`)

	// chatRe is conversation that needs no tool.
	chatRe = regexp.MustCompile(`(?i)^\s*(hi|hello|hey|thanks|thank you|ok|okay|sure|great|nice|cool|what can you do|who are you|how are you|good morning|good evening)\b`)
)

// policyFor is the turn's policy. With a decision model and an ambiguous
// request, d1 chooses; anything else, or any failure, falls back to code.
func (a *Agent) policyFor(ctx context.Context, req string) policy {
	p, sure := codePolicy(req)
	if sure || a.D == nil || !a.Policy {
		return p
	}
	dl := 250 * time.Millisecond
	if a.Deadline > 0 && a.Deadline < dl {
		dl = a.Deadline
	}
	ctx, cancel := context.WithTimeout(ctx, dl)
	defer cancel()
	st := map[string]any{"request": clipStr(req, 1200)}
	if last := a.lastReply(); last != "" {
		st["last_reply"] = clipStr(last, 600)
	}
	if len(a.files) > 0 {
		st["project"] = strings.Join(a.files[:min(20, len(a.files))], "\n")
	}
	q := map[string]any{"policy": map[string]any{
		"type":         "choice",
		"instructions": "What does `request` ask the assistant to do?",
		"criteria": map[string]any{
			"answer":  "Reply from what is already known. The request is chat, or a question that needs no project tool.",
			"inspect": "Look something up in the project: read, list or run a read-only command. Do not change files.",
			"run":     "Run a command or the tests and report the result. Do not change files.",
			"change":  "Change or create files, fix something, or complete work: read, edit and verify.",
		},
	}}
	ans, err := a.d1("policy").Ask(ctx, st, q)
	if err != nil {
		return p
	}
	if m, ok := ans.Raw["policy"].(map[string]any); ok {
		if c, _ := m["choice"].(string); c != "" {
			// a weak choice ("continue" answer 0.52 vs change 0.22) is
			// not worth overriding the code's default
			if conf, _ := m["confidence"].(float64); conf >= 0.6 {
				return parsePolicy(c)
			}
		}
	}
	return p
}

func parsePolicy(s string) policy {
	switch s {
	case "answer":
		return policyAnswer
	case "inspect":
		return policyInspect
	case "run":
		return policyRun
	case "change":
		return policyChange
	}
	return policyChange
}

// lastReply is the assistant's last text in this session, for "continue".
func (a *Agent) lastReply() string {
	for i := len(a.history) - 1; i >= 0; i-- {
		if a.history[i].Role == "assistant" && a.history[i].Content != "" {
			return a.history[i].Content
		}
	}
	return ""
}

func clipStr(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		s = strings.ToValidUTF8(s[:n], "")
	}
	return s
}
