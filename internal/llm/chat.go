package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// ToolStep is one executed command for a native tool-calling transcript.
type ToolStep struct {
	Command string
	Output  string
}

// Act runs one step of a model's own agent loop through the server's
// OpenAI-compatible chat endpoint with a run_command tool (llama-server
// --jinja renders the model's native tool-call format). It returns either a
// command to run or the model's answer.
func (c *Client) Act(ctx context.Context, system, task string, steps []ToolStep, temperature float64, seed, maxTokens int) (cmd, answer string, genTokens int, err error) {
	msgs := []map[string]any{{"role": "system", "content": system}, {"role": "user", "content": task}}
	for i, s := range steps {
		id := fmt.Sprintf("call_%d", i)
		args, _ := json.Marshal(map[string]string{"command": s.Command})
		msgs = append(msgs,
			map[string]any{"role": "assistant", "content": "", "tool_calls": []any{map[string]any{
				"id": id, "type": "function", "function": map[string]any{"name": "run_command", "arguments": string(args)}}}},
			map[string]any{"role": "tool", "tool_call_id": id, "content": s.Output})
	}
	body, _ := json.Marshal(map[string]any{
		"messages": msgs, "temperature": temperature, "seed": seed, "max_tokens": maxTokens, "cache_prompt": true,
		"chat_template_kwargs": map[string]any{"enable_thinking": false},
		"tools": []any{map[string]any{"type": "function", "function": map[string]any{
			"name": "run_command", "description": "Run a shell command in the project directory and see its output.",
			"parameters": map[string]any{"type": "object", "properties": map[string]any{
				"command": map[string]any{"type": "string", "description": "The shell command"}}, "required": []string{"command"}}}}},
	})
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", "", 0, err
	}
	hr.Header.Set("Content-Type", "application/json")
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(hr)
	if err != nil {
		return "", "", 0, fmt.Errorf("llm: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", "", 0, fmt.Errorf("llm: chat: %s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Choices) == 0 {
		return "", "", 0, fmt.Errorf("llm: chat: decode: %v", err)
	}
	m := out.Choices[0].Message
	if len(m.ToolCalls) > 0 {
		var a struct {
			Command string `json:"command"`
		}
		json.Unmarshal([]byte(m.ToolCalls[0].Function.Arguments), &a)
		if a.Command != "" {
			return a.Command, "", out.Usage.CompletionTokens, nil
		}
	}
	return "", strings.TrimSpace(m.Content), out.Usage.CompletionTokens, nil
}
