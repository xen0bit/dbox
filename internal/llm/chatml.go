package llm

import (
	"math"
	"strings"
)

func log(x float64) float64 { return math.Log(x) }
func exp(x float64) float64 { return math.Exp(x) }

// Message is one chat turn.
type Message struct {
	Role    string `json:"role" yaml:"role"` // system, user, assistant, tool
	Content string `json:"content" yaml:"content"`
}

// ChatML renders messages the way LFM3's template does, ending with an open
// assistant turn. think=false closes the reasoning block up front (direct
// answer); prefill is text the assistant turn starts with, which the model
// continues.
func ChatML(msgs []Message, think bool, prefill string) string {
	var b strings.Builder
	b.WriteString("<|startoftext|>")
	for _, m := range msgs {
		b.WriteString("<|im_start|>")
		b.WriteString(m.Role)
		b.WriteByte('\n')
		if m.Role == "tool" && !strings.Contains(m.Content, "<tool_response>") {
			b.WriteString("<tool_response>\n" + m.Content + "\n</tool_response>")
		} else {
			b.WriteString(m.Content)
		}
		b.WriteString("<|im_end|>\n")
	}
	b.WriteString("<|im_start|>assistant\n")
	if think {
		b.WriteString("<think>")
	} else {
		b.WriteString("<think></think>")
	}
	b.WriteString(prefill)
	return b.String()
}

// ParseChatML undoes ChatML: the messages, whether the reasoning block was
// left open, and the assistant prefill. ok is false for other prompts.
func ParseChatML(p string) (msgs []Message, think bool, prefill string, ok bool) {
	if !strings.HasPrefix(p, "<|startoftext|><|im_start|>") {
		return nil, false, "", false
	}
	parts := strings.Split(strings.TrimPrefix(p, "<|startoftext|>"), "<|im_start|>")
	for i, part := range parts {
		if part == "" {
			continue
		}
		role, body, _ := strings.Cut(part, "\n")
		if i == len(parts)-1 && role == "assistant" {
			switch {
			case strings.HasPrefix(body, "<think></think>"):
				prefill = strings.TrimPrefix(body, "<think></think>")
			case strings.HasPrefix(body, "<think>"):
				think, prefill = true, strings.TrimPrefix(body, "<think>")
			default:
				prefill = body
			}
			return msgs, think, prefill, true
		}
		body = strings.TrimSuffix(strings.TrimSuffix(body, "\n"), "<|im_end|>")
		if role == "tool" {
			body = strings.TrimSuffix(strings.TrimPrefix(body, "<tool_response>\n"), "\n</tool_response>")
		}
		msgs = append(msgs, Message{Role: role, Content: body})
	}
	return msgs, false, "", false
}
