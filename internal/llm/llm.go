// Package llm is dbox's small generative model: LFM3-1.7B served by a
// supervised llama-server child process. The agent only ever sees the
// Generator interface, so another backend (in-process ONNX, a remote API)
// can replace it.
//
// dbox renders prompts itself (ChatML, the template LFM3 and d1 share) and
// calls the raw /completion endpoint, so every token the model sees comes
// from an editable template file, never from a server-side chat template.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Request is one completion.
type Request struct {
	Prompt      string   `json:"prompt"`
	Grammar     string   `json:"grammar,omitempty"` // GBNF
	MaxTokens   int      `json:"n_predict"`
	Stop        []string `json:"stop,omitempty"`
	Temperature float64  `json:"temperature"`
	TopK        int      `json:"top_k,omitempty"`
	TopP        float64  `json:"top_p,omitempty"`
	Seed        int      `json:"seed"`
	NProbs      int      `json:"n_probs,omitempty"`
	CachePrompt bool     `json:"cache_prompt"`
}

// TokenProb is one generated token and its probability.
type TokenProb struct {
	Token string  `json:"token"`
	Prob  float64 `json:"prob"`
}

// Response is a completion's text and cost.
type Response struct {
	Text            string
	PromptTokens    int
	CachedTokens    int
	GeneratedTokens int
	Tokens          []TokenProb // filled when NProbs > 0
	PromptMS        float64
	GenerateMS      float64
	StoppedBy       string // "eos", "stop", "limit"
}

// MeanLogProb is the generated text's mean token log-probability, a cheap
// confidence signal (0 when no probabilities were requested).
func (r *Response) MeanLogProb() float64 {
	if len(r.Tokens) == 0 {
		return 0
	}
	var s float64
	for _, t := range r.Tokens {
		p := t.Prob
		if p <= 0 {
			p = 1e-9
		}
		s += log(p)
	}
	return s / float64(len(r.Tokens))
}

// DefaultStop ends a completion at the end of the turn or a stray
// reasoning close (which LFM3 sometimes emits after a direct answer).
var DefaultStop = []string{"<|im_end|>", "</think>"}

// Generator produces text.
type Generator interface {
	Complete(ctx context.Context, req Request) (*Response, error)
}

// Client talks to a llama-server.
type Client struct {
	URL  string
	HTTP *http.Client
	// ServerTemplate re-renders dbox's ChatML prompts with the model's own
	// chat template (POST /apply-template), for models that are not
	// ChatML-native (e.g. Gemma). Stops are then the model's own.
	ServerTemplate bool
	// Think turns on the model's reasoning for Chat at this effort
	// ("medium", "xhigh", ...): thinking-mode sampling and a larger token cap.
	Think string
}

// reformat turns a ChatML prompt into the served model's template.
func (c *Client) reformat(ctx context.Context, hc *http.Client, prompt string) (string, error) {
	msgs, think, prefill, ok := ParseChatML(prompt)
	if !ok {
		return prompt, nil
	}
	body, _ := json.Marshal(map[string]any{"messages": msgs, "add_generation_prompt": true,
		"chat_template_kwargs": map[string]any{"enable_thinking": think}})
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL+"/apply-template", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	hr.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(hr)
	if err != nil {
		return "", fmt.Errorf("llm: apply-template: %w", err)
	}
	defer resp.Body.Close()
	var out struct {
		Prompt string `json:"prompt"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Prompt == "" {
		return "", fmt.Errorf("llm: apply-template: %v (%s)", err, resp.Status)
	}
	return out.Prompt + prefill, nil
}

// Complete calls POST /completion.
func (c *Client) Complete(ctx context.Context, req Request) (*Response, error) {
	if req.MaxTokens == 0 {
		req.MaxTokens = 256
	}
	if req.Stop == nil {
		req.Stop = DefaultStop
	}
	hc0 := c.HTTP
	if hc0 == nil {
		hc0 = http.DefaultClient
	}
	if c.ServerTemplate {
		p, err := c.reformat(ctx, hc0, req.Prompt)
		if err != nil {
			return nil, err
		}
		req.Prompt = p
		var stop []string
		for _, s := range req.Stop {
			if s != "<|im_end|>" && s != "</think>" {
				stop = append(stop, s)
			}
		}
		req.Stop = stop
	}
	body, _ := json.Marshal(req)
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL+"/completion", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	hr.Header.Set("Content-Type", "application/json")
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(hr)
	if err != nil {
		return nil, fmt.Errorf("llm: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("llm: %s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}
	var out struct {
		Content      string `json:"content"`
		TokensCached int    `json:"tokens_cached"`
		StopType     string `json:"stop_type"`
		Timings      struct {
			PromptN     int     `json:"prompt_n"`
			PromptMS    float64 `json:"prompt_ms"`
			PredictedN  int     `json:"predicted_n"`
			PredictedMS float64 `json:"predicted_ms"`
			CacheN      int     `json:"cache_n"`
		} `json:"timings"`
		CompletionProbabilities []struct {
			Token   string  `json:"token"`
			Prob    float64 `json:"prob"`
			LogProb float64 `json:"logprob"`
		} `json:"completion_probabilities"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("llm: decode: %w", err)
	}
	r := &Response{
		Text: out.Content, PromptTokens: out.Timings.PromptN + out.Timings.CacheN, CachedTokens: out.Timings.CacheN,
		GeneratedTokens: out.Timings.PredictedN, PromptMS: out.Timings.PromptMS, GenerateMS: out.Timings.PredictedMS,
	}
	r.StoppedBy = out.StopType
	for _, p := range out.CompletionProbabilities {
		prob := p.Prob
		if prob == 0 && p.LogProb != 0 {
			prob = exp(p.LogProb)
		}
		r.Tokens = append(r.Tokens, TokenProb{Token: p.Token, Prob: prob})
	}
	return r, nil
}

// ServerConfig says how to launch llama-server.
type ServerConfig struct {
	Bin     string // llama-server; empty: FindServer()
	Model   string // GGUF path; empty: FindModel()
	Port    int    // 0: a free port
	Ctx     int    // context length; 0: 16384; -1: the model's full trained context (llama-server fits layers to free memory, maybe on the CPU)
	GPU     int    // layers on GPU; default 99
	Extra   []string
	LogPath string // server output; default discarded
}

// Server is a running llama-server child.
type Server struct {
	Client
	cmd  *exec.Cmd
	done chan error
	Load time.Duration
}

// FindServer locates llama-server: $DBOX_LLAMA_SERVER, PATH, ~/Projects/llama.cpp/build/bin.
func FindServer() (string, error) {
	if p := os.Getenv("DBOX_LLAMA_SERVER"); p != "" {
		return p, nil
	}
	if p, err := exec.LookPath("llama-server"); err == nil {
		return p, nil
	}
	if home, err := os.UserHomeDir(); err == nil {
		p := filepath.Join(home, "Projects", "llama.cpp", "build", "bin", "llama-server")
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", errors.New("llama-server not found: set DBOX_LLAMA_SERVER or put it on PATH")
}

// FindModel locates the LLM's GGUF: $DBOX_LLM_MODEL, else Ternary Bonsai 2
// 27B in ./models, next to the binary or in ~/.cache/dbox/models, else the
// older LFM3-1.7B.
func FindModel() (string, error) {
	if p := os.Getenv("DBOX_LLM_MODEL"); p != "" {
		return p, nil
	}
	home, _ := os.UserHomeDir()
	dirs := []string{"models", filepath.Join(home, ".cache", "dbox", "models")}
	if exe, err := os.Executable(); err == nil {
		dirs = append(dirs, filepath.Join(filepath.Dir(exe), "..", "models"))
	}
	dirs = append(dirs, filepath.Join(home, "Projects", "wsp", "models"))
	for _, pat := range []string{"Ternary-Bonsai-2-27B*.gguf", "LFM3-1.7B*.gguf"} {
		for _, dir := range dirs {
			if m, _ := filepath.Glob(filepath.Join(dir, pat)); len(m) > 0 {
				return filepath.Abs(m[0])
			}
		}
	}
	return "", errors.New("no LLM GGUF found (Ternary-Bonsai-2-27B or LFM3-1.7B in ./models or ~/.cache/dbox/models): set DBOX_LLM_MODEL")
}

// Start launches llama-server and waits until it is healthy.
func Start(ctx context.Context, cfg ServerConfig) (*Server, error) {
	var err error
	if cfg.Bin == "" {
		if cfg.Bin, err = FindServer(); err != nil {
			return nil, err
		}
	}
	if cfg.Model == "" {
		if cfg.Model, err = FindModel(); err != nil {
			return nil, err
		}
	}
	if cfg.Port == 0 {
		if cfg.Port, err = freePort(); err != nil {
			return nil, err
		}
	}
	if cfg.Ctx == 0 {
		cfg.Ctx = 16384
	}
	fit := cfg.Ctx < 0 && cfg.GPU == 0
	if cfg.Ctx < 0 {
		cfg.Ctx = 0 // llama-server: the context the model was trained with
	}
	if cfg.GPU == 0 {
		cfg.GPU = 99
	}
	args := []string{
		"-m", cfg.Model, "--host", "127.0.0.1", "--port", fmt.Sprint(cfg.Port),
		"-c", fmt.Sprint(cfg.Ctx), "-np", "1", "--no-webui", "--jinja", "-fa", "on",
	}
	if !fit {
		// all layers on the GPU; with a full context, llama-server instead
		// fits what it can into free memory
		args = append(args, "-ngl", fmt.Sprint(cfg.GPU))
	}
	if strings.Contains(filepath.Base(cfg.Model), "Bonsai") {
		// the model card's non-thinking sampling (requests set temperature)
		args = append(args, "--top-p", "0.8", "--top-k", "20", "--min-p", "0")
	}
	args = append(args, cfg.Extra...)
	start := time.Now()
	cmd := exec.Command(cfg.Bin, args...)
	// die with the parent: a killed eval must not leave a server holding the GPU
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if cfg.LogPath != "" {
		f, err := os.Create(cfg.LogPath)
		if err != nil {
			return nil, err
		}
		cmd.Stdout, cmd.Stderr = f, f
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("llama-server: %w", err)
	}
	s := &Server{Client: Client{URL: fmt.Sprintf("http://127.0.0.1:%d", cfg.Port), HTTP: &http.Client{}}, cmd: cmd, done: make(chan error, 1)}
	go func() { s.done <- cmd.Wait() }()
	deadline := time.Now().Add(180 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-s.done:
			return nil, fmt.Errorf("llama-server exited early (%v); see %s", err, cfg.LogPath)
		case <-ctx.Done():
			s.Stop()
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
		if healthy(s.URL) {
			s.Load = time.Since(start)
			return s, nil
		}
	}
	s.Stop()
	return nil, errors.New("llama-server not healthy after 180s")
}

// Stop terminates the server.
func (s *Server) Stop() {
	if s == nil || s.cmd == nil || s.cmd.Process == nil {
		return
	}
	_ = s.cmd.Process.Signal(os.Interrupt)
	select {
	case <-s.done:
	case <-time.After(10 * time.Second):
		_ = s.cmd.Process.Kill()
		<-s.done
	}
	s.cmd = nil
}

func healthy(url string) bool {
	c := http.Client{Timeout: time.Second}
	r, err := c.Get(url + "/health")
	if err != nil {
		return false
	}
	r.Body.Close()
	return r.StatusCode == http.StatusOK
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}
