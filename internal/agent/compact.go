package agent

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/xen0bit/dbox/internal/llm"
	"github.com/xen0bit/dbox/internal/trace"
)

// Compaction keeps a long session inside the LLM's context window, after
// opencode's (packages/core/src/session/compaction.ts, MIT, commit
// b6eedbdc). When the next request would not fit, the LLM is sent the
// conversation as it stands (the normal request, so the server's prompt
// cache is reused) followed by the summary prompt; the summary and the
// newest turns become one checkpoint message that later requests open
// with:
//
//	<conversation-checkpoint>
//	  <summary>S</summary>
//	  <recent-context>newest turns, as text</recent-context>
//	</conversation-checkpoint>
//
// A later compaction updates that checkpoint. A single request whose own
// tool calls outgrow the window has its older steps folded in too.

// summaryTemplate, summaryRules and the prompts below are opencode's, as
// written (without its legacy-format and subagent variants).
const summaryTemplate = `You MUST use this format for your response (you may omit sections that aren't applicable). Do not include the <template> tags in your response.
<template>
## Objective
- [one or two brief sentences describing what the user is trying to accomplish]

## Requirements
- [constraints, preferences, requirements, and scope boundaries stated by the user, or "(none)"]

## Decisions
- [decisions already made and why, or "(none)"]

## Work State
Break the objective into smaller goals and report which are completed, which are being worked on, and which are blocked.
### Completed
- [goals that have been completed; otherwise "(none)"]

### Active
- [goals currently being worked on; otherwise "(none)"]

### Blocked
- [anything blocking progress, and why; otherwise "(none)"]

## Next Move
1. [ordered list of next actions, or "(none)"]

## Relevant Files
List the files and directories, other than the current working directory, that another agent would need to open to continue this work. Include at most 15, most important first. Do not list every file that was read or changed. Include paths outside the current working directory when relevant. If none, write "(none)".
- ` + "`[file or directory path]`" + `: [brief reason it matters]

## Important Context
- [facts the next agent cannot continue without and cannot easily find on its own; or "(none)"]
</template>`

const summaryRules = `Rules:
- Keep each section concise. Use terse, single-line bullets, not prose paragraphs or nested lists.
- Prefer short references over detailed restatement. It is fine to leave out information the next agent can recover from the code or the files listed above.
- Preserve exact file paths, symbols, commands, error strings, URLs, and identifiers.
- Carry forward only user questions or requests that remain unanswered or require further action. Do not repeat ones that newer history has answered or resolved. Preserve exact wording when carrying one forward.
- Preserve consequential workflow state, including whether changes are uncommitted, committed, pushed, under review, or merged.
- Do not mention the summary process or that context was compacted.`

const compactNudge = "The previous response did not fill in the required summary template. Do not call tools. Return the summary as text using the exact section headings from the template."

// summaryPrompt is the message appended after the conversation: a first
// summary, or (update) a revision of the existing checkpoint.
func summaryPrompt(update bool) string {
	shared := []string{
		"Summarize only what the user and the assistant said and did. Leave out instructions and setup the assistant was given rather than told by the user: repository conventions, instruction files such as AGENTS.md, and environment details like the session ID. The next agent receives current versions of all of these separately.",
		summaryTemplate,
		summaryRules,
		"Do not continue the task or call tools.",
		"Return only the structured summary in the requested format. Do not include a preamble, explanation, or other commentary.",
	}
	if !update {
		return strings.Join(append([]string{"You MUST summarize the conversation above into a structured summary that will be given to another agent to resume the work."}, shared...), "\n\n")
	}
	return strings.Join(append([]string{
		"Update the existing checkpoint in the conversation above into one consolidated summary.",
		"Newer history always takes precedence over the existing checkpoint. Preserve previous information unless newer history clearly contradicts, supersedes, resolves, or makes it stale. If something is no longer relevant to continuing the work, you may remove it.",
		"Incorporate newer requirements, decisions, progress, and context. Reconcile Work State and Next Move: move completed work out of Active, remove resolved blockers and answered questions, and preserve unresolved or pending work.",
		"Return only the updated Markdown sections. Do not reproduce the `<conversation-checkpoint>`, `<summary>`, or `<recent-context>` wrapper tags from the previous checkpoint.",
	}, shared...), "\n\n")
}

// filled says whether a reply uses the template's headings.
func filled(text string) bool {
	for _, l := range strings.Split(summaryTemplate, "\n") {
		if strings.HasPrefix(l, "##") && strings.Contains("\n"+text+"\n", "\n"+strings.TrimSpace(l)+"\n") {
			return true
		}
	}
	return false
}

// checkpointMsg is the message later requests open with.
func checkpointMsg(summary, recent string) llm.Msg {
	return llm.Msg{Role: "user", Content: "<conversation-checkpoint>\n<summary>\n" + summary + "\n</summary>\n<recent-context>\n" + recent + "\n</recent-context>\n</conversation-checkpoint>"}
}

// transcript renders messages as text, each clipped to its first and last
// transcriptClip characters.
func transcript(msgs []llm.Msg) string {
	var b strings.Builder
	for _, m := range msgs {
		fmt.Fprintf(&b, "[%s] %s\n\n", m.Role, clipMiddle(m.Content, transcriptClip))
	}
	return strings.TrimSpace(b.String())
}

const transcriptClip = 2000 // opencode's TRANSCRIPT_CLIP

func clipMiddle(s string, n int) string {
	if len(s) <= 2*n {
		return s
	}
	return s[:n] + fmt.Sprintf("\n[... %d characters left out ...]\n", len(s)-2*n) + s[len(s)-n:]
}

const (
	defaultWindow = 16384 // when neither the config nor the endpoint says
	maxKeep       = 15000 // recent conversation kept verbatim, at most
)

// window is the LLM's context size: Config.Context, else what the endpoint
// reports, else defaultWindow.
func (a *Agent) window(ctx context.Context) int {
	if a.ctxWindow > 0 {
		return a.ctxWindow // asked, or learned from a rejected request
	}
	if a.Context > 0 {
		return a.Context
	}
	{
		a.ctxWindow = defaultWindow
		if s, ok := a.LLM.(interface {
			ContextSize(context.Context) (int, error)
		}); ok {
			if n, err := s.ContextSize(ctx); err == nil && n > 0 {
				a.ctxWindow = n
			}
		}
	}
	return a.ctxWindow
}

var nCtxRe = regexp.MustCompile(`"n_ctx":\s*(\d+)`)

// learnWindow lowers the window after the server rejected msgs as too long:
// to the size the error states (llama-server), else to below the rejected
// request's own size.
func (a *Agent) learnWindow(ctx context.Context, err error, msgs []llm.Msg, maxTokens int) {
	if m := nCtxRe.FindStringSubmatch(err.Error()); m != nil {
		if n, _ := strconv.Atoi(m[1]); n > 0 {
			a.ctxWindow = n
			return
		}
	}
	a.ctxWindow = min(a.window(ctx), max(a.tokens(msgs)+maxTokens-1, 1024))
}

// reserve is the room kept free for the reply: 15% of the window, or the
// reply budget (with thinking) when that is more.
func (a *Agent) reserve(w, maxTokens int) int {
	r := maxTokens
	if b, ok := a.LLM.(interface{ ReplyBudget(int) int }); ok {
		r = b.ReplyBudget(maxTokens)
	}
	return max(r, w*15/100)
}

// compactReply is the summary's token budget: 2000, less on a small window.
func compactReply(w int) int { return min(2000, max(512, w/8)) }

// shrinkSteps: after each "too long" rejection, the transcript aims at this
// share of its room (opencode's SHRINK_STEPS).
var shrinkSteps = []float64{1, 0.85, 0.7, 0.5, 0.35}

// keepTokens is how much recent conversation stays verbatim.
func keepTokens(w int) int { return min(maxKeep, w*30/100) }

// tokens estimates what msgs cost, from their characters and the ratio the
// server's counts showed so far.
func (a *Agent) tokens(msgs []llm.Msg) int {
	cpt := a.charsPerTok
	if cpt == 0 {
		cpt = 3.2 // cautious until calibrated
	}
	return int(float64(chars(msgs))/cpt) + 8*len(msgs)
}

func chars(msgs []llm.Msg) int {
	n := 0
	for _, m := range msgs {
		n += len(m.Content)
		for _, c := range m.Calls {
			n += len(c.Name) + len(c.Args)
		}
	}
	return n
}

// calibrate updates the characters-per-token ratio from a server's count.
func (a *Agent) calibrate(msgs []llm.Msg, promptTokens int) {
	if promptTokens < 200 {
		return
	}
	c := float64(chars(msgs)) / float64(promptTokens)
	if a.charsPerTok == 0 {
		a.charsPerTok = c
	} else {
		a.charsPerTok = 0.7*a.charsPerTok + 0.3*c
	}
}

// overflows says whether msgs plus the reply's room would not fit.
func (a *Agent) overflows(ctx context.Context, msgs []llm.Msg) bool {
	w := a.window(ctx)
	return a.tokens(msgs)+a.reserve(w, a.replyBudget(ctx)) > w
}

// compact replaces the older conversation (and, when this request's own
// steps are too long, its older steps) with a checkpoint. force folds all it
// can: every earlier turn but the last, every step but the last two. t is
// nil between turns.
func (a *Agent) compact(ctx context.Context, t *turn, hist *[]done, force bool) error {
	w := a.window(ctx)
	keep := keepTokens(w)
	if force {
		keep = 0
	}
	// the newest turns that fit in keep stay, as the checkpoint's recent context
	cut := len(a.history)
	for cut >= 2 && a.tokens(a.history[cut-2:]) <= keep {
		cut -= 2
	}
	if force && cut == len(a.history) && cut >= 2 {
		cut -= 2 // keep the last turn even when it alone is over
	}
	old, kept := a.history[:cut], a.history[cut:]
	// this request's steps: fold all but the last two when they alone take
	// more than half the window, when there is no older turn to fold, or forced
	var fold []done
	if t != nil && hist != nil && len(*hist) > 2 {
		var steps []llm.Msg
		for _, h := range *hist {
			steps = append(steps, llm.Msg{Calls: []llm.ToolCall{h.call}}, llm.Msg{Content: h.out})
		}
		if force || a.tokens(steps) > w/2 || len(old) == 0 {
			fold = (*hist)[:len(*hist)-2]
		}
	}
	if len(old) == 0 && len(fold) == 0 && a.checkpoint == "" {
		a.emit("note", "compaction: nothing to compact yet", 0)
		return nil
	}

	prompt := summaryPrompt(a.checkpoint != "")
	// first choice: the conversation as the next request would send it,
	// then the prompt (the server reuses its cached prefix)
	task := turn{}
	if t != nil {
		task = *t
	}
	var steps []done
	if hist != nil {
		steps = *hist
	}
	full := a.messages(&task, steps)
	if t == nil {
		full = full[:len(full)-1] // between turns there is no request
	}
	full = append(full, llm.Msg{Role: "user", Content: prompt})
	// otherwise: what is being folded, as text, sized to fit
	var b strings.Builder
	if a.checkpoint != "" {
		b.WriteString(checkpointMsg(a.checkpoint, a.recent).Content + "\n\n")
	}
	b.WriteString(transcript(old))
	if t != nil {
		fmt.Fprintf(&b, "\n\n[user] %s", t.task)
		for _, h := range fold {
			fmt.Fprintf(&b, "\n\n[assistant] %s %s\n[tool] %s", h.call.Name, h.call.Args, clipMiddle(h.out, transcriptClip/2))
		}
	}
	text := b.String()
	asText := func(w int, share float64) []llm.Msg {
		room := int(float64(w-compactReply(w)-a.tokens([]llm.Msg{{Content: prompt}})-200) * share * max(a.charsPerTok, 3.2))
		tx := text
		if room <= 0 {
			tx = ""
		} else if len(tx) > room {
			tx = "[... the oldest part left out ...]\n" + tx[len(tx)-room:]
		}
		return []llm.Msg{{Role: "user", Content: tx}, {Role: "user", Content: prompt}}
	}
	start := time.Now()
	r, err := a.summarize(ctx, full, asText)
	if err != nil {
		return err
	}
	a.Trace.Add(trace.Record{Kind: trace.KindLLM, Turn: a.turn, MS: ms(start), Template: "compact", Text: r.Text, GenTokens: r.GenTokens})
	a.checkpoint, a.recent = strings.TrimSpace(r.Text), transcript(kept)
	a.history = nil
	if len(fold) > 0 {
		*hist = append([]done(nil), (*hist)[len(fold):]...)
	}
	a.emit("compact", fmt.Sprintf("folded %d messages and %d steps into the checkpoint", len(old), len(fold)), 0)
	return nil
}

// summarize sends a compaction request: the full conversation when it
// fits, else (or once the server rejects it) the text form, shrinking after
// each rejection; a reply that skips the template gets one nudge.
func (a *Agent) summarize(ctx context.Context, full []llm.Msg, asText func(w int, share float64) []llm.Msg) (llm.ChatReply, error) {
	var r llm.ChatReply
	var err error
	msgs := full
	w := a.window(ctx)
	sent := false
	if a.tokens(full)+compactReply(w) <= w {
		r, err = a.LLM.Chat(ctx, full, nil, 0, a.Seed, compactReply(w))
		sent = true
		if llm.IsContextError(err) {
			a.learnWindow(ctx, err, full, compactReply(w))
		}
	}
	if !sent || llm.IsContextError(err) {
		for _, share := range shrinkSteps {
			w = a.window(ctx)
			msgs = asText(w, share)
			r, err = a.LLM.Chat(ctx, msgs, nil, 0, a.Seed, compactReply(w))
			if !llm.IsContextError(err) {
				break
			}
			a.learnWindow(ctx, err, msgs, compactReply(w))
		}
	}
	if err != nil {
		return r, fmt.Errorf("compaction: %w", err)
	}
	a.calibrate(msgs, r.PromptTokens)
	if filled(r.Text) {
		return r, nil
	}
	msgs = append(msgs, llm.Msg{Role: "assistant", Content: r.Text}, llm.Msg{Role: "user", Content: compactNudge})
	r, err = a.LLM.Chat(ctx, msgs, nil, 0, a.Seed, compactReply(w))
	if err != nil {
		return r, fmt.Errorf("compaction: %w", err)
	}
	if !filled(r.Text) {
		if strings.TrimSpace(r.Text) == "" {
			return r, fmt.Errorf("compaction produced no summary")
		}
		return r, fmt.Errorf("compaction summary did not match the required template")
	}
	return r, nil
}

// Compact folds the session into its summary now (all but the last turn).
func (a *Agent) Compact(ctx context.Context) error {
	if a.LLM == nil {
		return fmt.Errorf("no LLM")
	}
	return a.compact(ctx, nil, nil, true)
}

// Usage is the conversation's estimated size and the window, in tokens.
func (a *Agent) Usage(ctx context.Context) (used, window int) {
	return a.tokens(a.messages(&turn{}, nil)), a.window(ctx)
}

// Summary is the session's checkpoint summary ("" before any compaction).
func (a *Agent) Summary() string { return a.checkpoint }
