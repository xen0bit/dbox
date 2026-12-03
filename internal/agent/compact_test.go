package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/xen0bit/dbox/internal/llm"
)

// window is a fake LLM with a small context: it fails requests that do not
// fit (like llama-server), answers compaction calls with a summary, and
// replies to requests (or runs a scripted tool call).
type window struct {
	size      int // tokens, counted as chars/4
	compacts  int
	seen      []int // request sizes
	toolCalls []llm.ToolCall
	summaries []string
}

func (w *window) Chat(_ context.Context, msgs []llm.Msg, tools []llm.Tool, _ float64, _, maxTokens int) (llm.ChatReply, error) {
	n := chars(msgs) / 4
	w.seen = append(w.seen, n)
	if n+maxTokens > w.size {
		return llm.ChatReply{}, errors.New(`llm: chat: 400: {"error":{"type":"exceed_context_size_error"}}`)
	}
	if tools == nil {
		w.compacts++
		var all []string
		for _, m := range msgs {
			all = append(all, m.Content)
		}
		w.summaries = append(w.summaries, strings.Join(all, "\n"))
		return llm.ChatReply{Text: fmt.Sprintf("## Objective\nsummary %d", w.compacts), PromptTokens: n}, nil
	}
	if len(w.toolCalls) > 0 {
		c := w.toolCalls[0]
		w.toolCalls = w.toolCalls[1:]
		return llm.ChatReply{Calls: []llm.ToolCall{c}, PromptTokens: n}, nil
	}
	return llm.ChatReply{Text: "reply " + strings.Repeat("x", 1200), PromptTokens: n}, nil
}

func (w *window) ChatJSON(context.Context, []llm.Msg, map[string]any, float64, int, int) (llm.ChatReply, error) {
	return llm.ChatReply{Text: "{}"}, nil
}

func TestCompactLongSession(t *testing.T) {
	ctx := context.Background()
	w := &window{size: 4000}
	a := New(Config{D: fakeD1{}, LLM: w, Context: 4000})
	for i := 0; i < 30; i++ {
		if _, err := a.loop(ctx, &turn{task: fmt.Sprintf("request %d: %s", i, strings.Repeat("y", 800))}); err != nil {
			t.Fatalf("turn %d: %v", i, err)
		}
		a.history = append(a.history, llm.Msg{Role: "user", Content: fmt.Sprintf("request %d: %s", i, strings.Repeat("y", 800))},
			llm.Msg{Role: "assistant", Content: "reply " + strings.Repeat("x", 1200)})
	}
	if w.compacts == 0 || a.checkpoint == "" {
		t.Fatalf("no compaction in a long session (compacts %d)", w.compacts)
	}
	if len(a.history) == 0 || len(a.history) >= 60 {
		t.Fatalf("history after compaction: %d messages", len(a.history))
	}
	for _, n := range w.seen {
		if n > 4000 {
			t.Fatalf("a request of ~%d tokens was sent to a 4000-token window", n)
		}
	}
	// a later compaction updates the earlier summary
	if len(w.summaries) < 2 || !strings.Contains(w.summaries[1], "<summary>\n## Objective\nsummary 1\n</summary>") ||
		!strings.Contains(w.summaries[1], "Update the existing checkpoint") {
		t.Fatalf("the second compaction did not update the first checkpoint")
	}
	if !strings.Contains(w.summaries[0], "You MUST summarize the conversation above") {
		t.Fatal("the first compaction did not use the first-summary prompt")
	}
	m := a.messages(&turn{task: "next"}, nil)
	if !strings.HasPrefix(m[1].Content, "<conversation-checkpoint>") || strings.Contains(m[0].Content, "summary") {
		t.Fatal("later requests do not open with the checkpoint")
	}
}

func TestCompactOnContextError(t *testing.T) {
	ctx := context.Background()
	w := &window{size: 3000}
	// the agent believes the window is far larger, so only the server's
	// error tells it to compact
	a := New(Config{D: fakeD1{}, LLM: w, Context: 100000})
	for i := 0; i < 8; i++ {
		a.history = append(a.history, llm.Msg{Role: "user", Content: strings.Repeat("q", 1200)}, llm.Msg{Role: "assistant", Content: strings.Repeat("r", 1200)})
	}
	reply, err := a.loop(ctx, &turn{task: "go on"})
	if err != nil || !strings.HasPrefix(reply, "reply") {
		t.Fatalf("reply %q, err %v", reply, err)
	}
	if w.compacts != 1 || len(a.history) != 0 || !strings.Contains(a.recent, strings.Repeat("r", 100)) {
		t.Fatalf("compacts %d, history %d, recent %d chars (want 1, 0, the last turn)", w.compacts, len(a.history), len(a.recent))
	}
}

func TestCompactFoldsLongRequest(t *testing.T) {
	ctx := context.Background()
	ws := open(t)
	big := strings.Repeat("line of output\n", 400)
	ws.WriteFile(ctx, "big.txt", []byte(big))
	w := &window{size: 2500}
	for i := 0; i < 8; i++ {
		w.toolCalls = append(w.toolCalls, llm.ToolCall{ID: fmt.Sprint(i), Name: "run", Args: `{"command": "cat big.txt"}`})
	}
	a := New(Config{D: fakeD1{}, LLM: w, W: ws, Context: 2500, Steps: 12})
	reply, err := a.loop(ctx, &turn{task: "read big.txt many times"})
	if err != nil || !strings.HasPrefix(reply, "reply") {
		t.Fatalf("reply %q, err %v", reply, err)
	}
	if w.compacts == 0 || !strings.Contains(w.summaries[0], "read big.txt many times") {
		t.Fatalf("the request's own steps were not folded (compacts %d)", w.compacts)
	}
}

func TestLearnWindowFromServerError(t *testing.T) {
	a := New(Config{D: fakeD1{}, LLM: &window{}, Context: 100000})
	err := errors.New(`llm: chat: 400 Bad Request: {"error":{"code":400,"message":"request (40012 tokens) exceeds the available context size (32768 tokens), try increasing it","type":"exceed_context_size_error","n_prompt_tokens":40012,"n_ctx":32768}}`)
	if !llm.IsContextError(err) {
		t.Fatal("not recognised as a context error")
	}
	a.learnWindow(context.Background(), err, nil, 1000)
	if w := a.window(context.Background()); w != 32768 {
		t.Fatalf("window %d, want 32768", w)
	}
}

// a reply without the template gets one nudge, then fails
type plain struct{ n int }

func (p *plain) Chat(_ context.Context, msgs []llm.Msg, _ []llm.Tool, _ float64, _, _ int) (llm.ChatReply, error) {
	p.n++
	if strings.Contains(msgs[len(msgs)-1].Content, "did not fill in the required summary template") && p.n == 2 {
		return llm.ChatReply{Text: "## Objective\n- go on"}, nil
	}
	return llm.ChatReply{Text: "Sure, here is a summary: things happened."}, nil
}
func (p *plain) ChatJSON(context.Context, []llm.Msg, map[string]any, float64, int, int) (llm.ChatReply, error) {
	return llm.ChatReply{}, nil
}

func TestCompactNudge(t *testing.T) {
	p := &plain{}
	a := New(Config{D: fakeD1{}, LLM: p, Context: 100000})
	a.history = []llm.Msg{{Role: "user", Content: "a"}, {Role: "assistant", Content: "b"}, {Role: "user", Content: "c"}, {Role: "assistant", Content: "d"}}
	if err := a.Compact(context.Background()); err != nil || p.n != 2 || a.Summary() != "## Objective\n- go on" {
		t.Fatalf("nudge: err %v, calls %d, summary %q", err, p.n, a.Summary())
	}
	p.n = 10 // no more good replies
	a.history = []llm.Msg{{Role: "user", Content: "e"}, {Role: "assistant", Content: "f"}, {Role: "user", Content: "g"}, {Role: "assistant", Content: "h"}}
	if err := a.Compact(context.Background()); err == nil || !strings.Contains(err.Error(), "template") {
		t.Fatalf("a reply that never fills the template: %v", err)
	}
}
