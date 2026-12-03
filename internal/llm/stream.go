package llm

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
)

// Delta is one piece of a streamed reply.
type Delta struct {
	Kind string // content, reasoning, call (a tool call's name, then its arguments in pieces)
	Text string
	Name string // for call: the tool's name, on its first piece
}

type streamKey struct{}

// WithStream makes chat requests made with the returned context stream
// their reply to fn as it is generated. The reply is returned whole as
// before; fn only watches.
func WithStream(ctx context.Context, fn func(Delta)) context.Context {
	return context.WithValue(ctx, streamKey{}, fn)
}

func streamOf(ctx context.Context) func(Delta) {
	fn, _ := ctx.Value(streamKey{}).(func(Delta))
	return fn
}

// readStream reads an OpenAI-style server-sent event stream into a reply,
// passing each piece to fn.
func readStream(body io.Reader, fn func(Delta)) (ChatReply, error) {
	type callAcc struct {
		id, name string
		args     strings.Builder
	}
	var (
		text  strings.Builder
		calls = map[int]*callAcc{}
		r     ChatReply
	)
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		var ev struct {
			Choices []struct {
				FinishReason string `json:"finish_reason"`
				Delta        struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
					ToolCalls        []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *struct {
				CompletionTokens int `json:"completion_tokens"`
				PromptTokens     int `json:"prompt_tokens"`
			} `json:"usage"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			return ChatReply{}, fmt.Errorf("llm: chat: stream decode: %v", err)
		}
		if ev.Error != nil {
			return ChatReply{}, fmt.Errorf("llm: chat: %s", ev.Error.Message)
		}
		if ev.Usage != nil {
			r.GenTokens, r.PromptTokens = ev.Usage.CompletionTokens, ev.Usage.PromptTokens
		}
		for _, ch := range ev.Choices {
			if ch.FinishReason != "" {
				r.Finish = ch.FinishReason
			}
			d := ch.Delta
			if d.ReasoningContent != "" {
				fn(Delta{Kind: "reasoning", Text: d.ReasoningContent})
			}
			if d.Content != "" {
				text.WriteString(d.Content)
				fn(Delta{Kind: "content", Text: d.Content})
			}
			for _, tc := range d.ToolCalls {
				c := calls[tc.Index]
				if c == nil {
					c = &callAcc{}
					calls[tc.Index] = c
				}
				if tc.ID != "" {
					c.id = tc.ID
				}
				first := c.name == "" && tc.Function.Name != ""
				if first {
					c.name = tc.Function.Name
				}
				c.args.WriteString(tc.Function.Arguments)
				if first || tc.Function.Arguments != "" {
					dl := Delta{Kind: "call", Text: tc.Function.Arguments}
					if first {
						dl.Name = c.name
					}
					fn(dl)
				}
			}
		}
	}
	if err := sc.Err(); err != nil {
		return ChatReply{}, fmt.Errorf("llm: chat: stream: %w", err)
	}
	r.Text = strings.TrimSpace(text.String())
	idx := make([]int, 0, len(calls))
	for i := range calls {
		idx = append(idx, i)
	}
	sort.Ints(idx)
	for _, i := range idx {
		c := calls[i]
		r.Calls = append(r.Calls, ToolCall{ID: c.id, Name: c.name, Args: c.args.String()})
	}
	return r, nil
}
