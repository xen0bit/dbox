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

// Tool is a function the model may call (OpenAI-compatible schema).
type Tool struct {
	Name, Description string
	Params            map[string]any // JSON schema of the arguments
}

// ToolCall is one call the model made.
type ToolCall struct {
	ID, Name string
	Args     string // JSON
}

// Msg is one chat message. Assistant messages may carry calls; tool
// messages answer one call by ID.
type Msg struct {
	Role, Content string
	Calls         []ToolCall
	CallID        string
}

// ChatReply is the model's turn: tool calls, or text.
type ChatReply struct {
	Calls        []ToolCall
	Text         string
	GenTokens    int
	PromptTokens int    // as the server counted the request; 0 if not reported
	Finish       string // why generation stopped: stop, length (the token limit), tool_calls
}

// IsContextError reports whether err is the server rejecting a request as
// longer than its context (llama-server, OpenAI-style servers).
func IsContextError(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "exceed_context_size_error") || strings.Contains(s, "context_length_exceeded") ||
		strings.Contains(s, "exceeds the available context") || strings.Contains(s, "maximum context length")
}

// IsCutOffCall reports whether the server rejected a reply because its tool
// call was not valid JSON: usually the call ran past the reply's token limit.
func IsCutOffCall(err error) bool {
	return err != nil && strings.Contains(err.Error(), "Failed to parse tool call arguments")
}

// ContextSize asks the server for its context window (llama-server's
// /props); an error when the endpoint does not say.
func (c *Client) ContextSize(ctx context.Context) (int, error) {
	hr, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL+"/props", nil)
	if err != nil {
		return 0, err
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(hr)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	var p struct {
		Settings struct {
			NCtx int `json:"n_ctx"`
		} `json:"default_generation_settings"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&p); err != nil || p.Settings.NCtx == 0 {
		return 0, fmt.Errorf("llm: %s does not report its context size", c.URL)
	}
	return p.Settings.NCtx, nil
}

// ReplyBudget is the tokens a reply of maxTokens may take, thinking included.
func (c *Client) ReplyBudget(maxTokens int) int {
	if c.Think != "" {
		return maxTokens + thinkTokens
	}
	return maxTokens
}

// thinkTokens is the extra room a thinking reply gets.
const thinkTokens = 12000

// Chat runs one completion with tools through /v1/chat/completions (any
// OpenAI-compatible endpoint; llama-server renders the model's own tool
// format with --jinja).
func (c *Client) Chat(ctx context.Context, msgs []Msg, tools []Tool, temperature float64, seed, maxTokens int) (ChatReply, error) {
	return c.chat(ctx, msgs, tools, temperature, seed, maxTokens, nil, Extra{})
}

// Extra are a completion's less common settings.
type Extra struct {
	// Prefill starts the reply: the model continues it (llama-server's
	// continue_final_message). The prompt before it is unchanged, so the
	// prompt cache holds. The reply's calls are parsed with it included.
	Prefill string
	Stop    []string
}

// ChatWith is Chat with extra settings.
func (c *Client) ChatWith(ctx context.Context, msgs []Msg, tools []Tool, temperature float64, seed, maxTokens int, x Extra) (ChatReply, error) {
	return c.chat(ctx, msgs, tools, temperature, seed, maxTokens, nil, x)
}

// ChatJSON runs one completion whose content must match a JSON schema (the
// server constrains generation to it), with the client's thinking setting
// (whose sampling replaces temperature).
func (c *Client) ChatJSON(ctx context.Context, msgs []Msg, schema map[string]any, temperature float64, seed, maxTokens int) (ChatReply, error) {
	return c.chat(ctx, msgs, nil, temperature, seed, maxTokens, schema, Extra{})
}

func (c *Client) chat(ctx context.Context, msgs []Msg, tools []Tool, temperature float64, seed, maxTokens int, schema map[string]any, x Extra) (ChatReply, error) {
	wire := wireMsgs(msgs)
	if x.Prefill != "" {
		wire = append(wire, map[string]any{"role": "assistant", "content": x.Prefill})
	}
	req, err := c.request(wire, tools, temperature, seed, maxTokens, schema)
	if err != nil {
		return ChatReply{}, err
	}
	if x.Prefill != "" {
		req["continue_final_message"] = true
		req["add_generation_prompt"] = false
	}
	if len(x.Stop) > 0 {
		req["stop"] = x.Stop
	}
	return c.send(ctx, req)
}

func wireMsgs(msgs []Msg) []map[string]any {
	var wire []map[string]any
	for _, m := range msgs {
		w := map[string]any{"role": m.Role, "content": m.Content}
		if len(m.Calls) > 0 {
			var cs []any
			for _, tc := range m.Calls {
				cs = append(cs, map[string]any{"id": tc.ID, "type": "function", "function": map[string]any{"name": tc.Name, "arguments": tc.Args}})
			}
			w["tool_calls"] = cs
		}
		if m.CallID != "" {
			w["tool_call_id"] = m.CallID
		}
		wire = append(wire, w)
	}
	return wire
}

func wireTools(tools []Tool) []any {
	var ts []any
	for _, t := range tools {
		ts = append(ts, map[string]any{"type": "function", "function": map[string]any{"name": t.Name, "description": t.Description, "parameters": t.Params}})
	}
	return ts
}

func (c *Client) request(wire []map[string]any, tools []Tool, temperature float64, seed, maxTokens int, schema map[string]any) (map[string]any, error) {
	ts := wireTools(tools)
	req := map[string]any{"messages": wire, "temperature": temperature, "seed": seed, "max_tokens": maxTokens, "cache_prompt": true,
		"chat_template_kwargs": map[string]any{"enable_thinking": false}}
	if c.Think != "" {
		// the model card's thinking-mode sampling; the reasoning comes back
		// apart from the content, which is all callers see
		req["chat_template_kwargs"] = map[string]any{"enable_thinking": true, "reasoning_effort": c.Think}
		req["temperature"], req["top_p"], req["top_k"], req["min_p"] = 1.0, 0.95, 20, 0.05
		req["max_tokens"] = maxTokens + thinkTokens
	}
	if len(ts) > 0 {
		req["tools"] = ts
	}
	if schema != nil {
		req["response_format"] = map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "answer", "schema": schema}}
	}
	return req, nil
}

func (c *Client) send(ctx context.Context, req map[string]any) (ChatReply, error) {
	onDelta := streamOf(ctx)
	if onDelta != nil {
		req["stream"] = true
		req["stream_options"] = map[string]any{"include_usage": true}
	}
	body, _ := json.Marshal(req)
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return ChatReply{}, err
	}
	hr.Header.Set("Content-Type", "application/json")
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(hr)
	if err != nil {
		return ChatReply{}, fmt.Errorf("llm: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK && onDelta != nil {
		return readStream(resp.Body, onDelta)
	}
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return ChatReply{}, fmt.Errorf("llm: chat: %s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}
	var out struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			CompletionTokens int `json:"completion_tokens"`
			PromptTokens     int `json:"prompt_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Choices) == 0 {
		return ChatReply{}, fmt.Errorf("llm: chat: decode: %v", err)
	}
	m := out.Choices[0].Message
	r := ChatReply{Text: strings.TrimSpace(m.Content), GenTokens: out.Usage.CompletionTokens, PromptTokens: out.Usage.PromptTokens, Finish: out.Choices[0].FinishReason}
	for _, tc := range m.ToolCalls {
		r.Calls = append(r.Calls, ToolCall{ID: tc.ID, Name: tc.Function.Name, Args: tc.Function.Arguments})
	}
	return r, nil
}

// CallPrefix finds how the model's template writes a call of tool name
// with param first: the text a reply starts with up to param's value
// (prefix), and the text that ends the call (stop). It renders a call
// through the server's /apply-template, so it follows any template.
func (c *Client) CallPrefix(ctx context.Context, tools []Tool, name, param string) (prefix, stop string, err error) {
	const mark = "917253"
	render := func(msgs []Msg) (string, error) {
		body, _ := json.Marshal(map[string]any{"messages": wireMsgs(msgs), "tools": wireTools(tools),
			"chat_template_kwargs": map[string]any{"enable_thinking": c.Think != ""}})
		hr, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL+"/apply-template", bytes.NewReader(body))
		if err != nil {
			return "", err
		}
		hr.Header.Set("Content-Type", "application/json")
		hc := c.HTTP
		if hc == nil {
			hc = http.DefaultClient
		}
		resp, err := hc.Do(hr)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		var out struct {
			Prompt string `json:"prompt"`
		}
		if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&out) != nil || out.Prompt == "" {
			return "", fmt.Errorf("llm: %s has no /apply-template", c.URL)
		}
		return out.Prompt, nil
	}
	user := []Msg{{Role: "user", Content: "u"}}
	gen, err := render(user)
	if err != nil {
		return "", "", err
	}
	args, _ := json.Marshal(map[string]any{param: json.Number(mark)})
	withCall, err := render(append(user, Msg{Role: "assistant", Calls: []ToolCall{{ID: "x", Name: name, Args: string(args)}}},
		Msg{Role: "tool", CallID: "x", Content: "r"})) // a last call would be taken as a reply to continue
	if err != nil {
		return "", "", err
	}
	i := strings.Index(withCall, mark)
	if i < 0 {
		return "", "", fmt.Errorf("llm: the template does not show call arguments")
	}
	// the call starts where the rendering with it leaves the generation
	// prompt (an empty thinking block in between is the template's own)
	n := 0
	for n < len(gen) && n < i && gen[n] == withCall[n] {
		n++
	}
	prefix = withCall[n:i]
	for _, t := range []string{"</think>", "<think>"} {
		prefix = strings.TrimPrefix(strings.TrimLeft(prefix, " \n"), t)
	}
	prefix = strings.TrimLeft(prefix, " \n")
	if !strings.Contains(prefix, name) {
		return "", "", fmt.Errorf("llm: could not find the call's start in the template (%q)", prefix)
	}
	// the call ends with the last line before the message's end
	rest := withCall[i+len(mark):]
	if j := strings.Index(rest, "<|"); j >= 0 {
		rest = rest[:j]
	}
	lines := strings.Split(strings.TrimSpace(rest), "\n")
	stop = strings.TrimSpace(lines[len(lines)-1])
	if stop == "" || strings.Contains(stop, mark) {
		return "", "", fmt.Errorf("llm: could not find the call's end in the template")
	}
	return prefix, stop, nil
}
