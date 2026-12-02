package decide

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/xen0bit/dbox/internal/d1/prompt"
)

// SystemOne is a decision model behind llama.cpp's (or TypeSafe's)
// /v1/systemone endpoint. That API answers choice, noul and score only: span
// reads (text, number, date) are rewritten into choices by Enum, so wrap a
// SystemOne in Enum before giving it to the agent.
type SystemOne struct {
	URL        string // base, e.g. http://127.0.0.1:9941
	Model      string // optional "model" field
	MaxOptions int    // per choice; 0 = 255
	HTTP       *http.Client
	mu         sync.Mutex
}

func (s *SystemOne) maxOptions() int {
	if s.MaxOptions > 0 {
		return s.MaxOptions
	}
	return 255
}

// Ask sends the native questions in one request.
func (s *SystemOne) Ask(ctx context.Context, state any, questions map[string]any) (*Answers, error) {
	for id, q := range questions {
		m, _ := q.(map[string]any)
		switch m["type"] {
		case "choice", "noul", "score":
		default:
			return nil, fmt.Errorf("systemone: question %q has type %v; wrap the model in decide.Enum for span reads", id, m["type"])
		}
	}
	var buf bytes.Buffer
	buf.WriteString(`{"state":`)
	if err := encodeOrdered(&buf, state); err != nil {
		return nil, err
	}
	buf.WriteString(`,"questions":`)
	qb, err := json.Marshal(wireQuestions(questions))
	if err != nil {
		return nil, err
	}
	buf.Write(qb)
	if s.Model != "" {
		mb, _ := json.Marshal(s.Model)
		buf.WriteString(`,"model":`)
		buf.Write(mb)
	}
	buf.WriteString("}")
	t := time.Now()
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(s.URL, "/")+"/v1/systemone", &buf)
	if err != nil {
		return nil, err
	}
	hr.Header.Set("Content-Type", "application/json")
	hc := s.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(hr)
	if err != nil {
		return nil, fmt.Errorf("systemone: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("systemone: %s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}
	var out struct {
		Answers map[string]any `json:"answers"`
		Usage   struct {
			InputTokens int `json:"input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("systemone: decode: %w", err)
	}
	for id := range questions {
		if _, ok := out.Answers[id]; !ok {
			return nil, fmt.Errorf("systemone: no answer to %q", id)
		}
	}
	return &Answers{Raw: out.Answers, InputTokens: out.Usage.InputTokens, Seconds: time.Since(t).Seconds()}, nil
}

// wireQuestions keeps only the keys the API defines (d1 extras such as
// "multiple" or "range" would be rejected or ignored).
func wireQuestions(qs map[string]any) map[string]any {
	out := map[string]any{}
	for id, q := range qs {
		m, _ := q.(map[string]any)
		w := map[string]any{"type": m["type"], "instructions": m["instructions"]}
		if c, ok := m["criteria"]; ok && c != nil {
			w["criteria"] = c
		}
		out[id] = w
	}
	return out
}

// encodeOrdered writes JSON keeping prompt.Object key order.
func encodeOrdered(w *bytes.Buffer, v any) error {
	switch x := v.(type) {
	case prompt.Object:
		w.WriteByte('{')
		for i, m := range x {
			if i > 0 {
				w.WriteByte(',')
			}
			kb, _ := json.Marshal(m.Key)
			w.Write(kb)
			w.WriteByte(':')
			if err := encodeOrdered(w, m.Value); err != nil {
				return err
			}
		}
		w.WriteByte('}')
	case []any:
		w.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				w.WriteByte(',')
			}
			if err := encodeOrdered(w, e); err != nil {
				return err
			}
		}
		w.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		o := make(prompt.Object, 0, len(keys))
		for _, k := range keys {
			o = append(o, prompt.Member{Key: k, Value: x[k]})
		}
		return encodeOrdered(w, o)
	default:
		n := normalize(v)
		switch n.(type) {
		case prompt.Object, []any, map[string]any:
			return encodeOrdered(w, n)
		}
		b, err := json.Marshal(n)
		if err != nil {
			return err
		}
		w.Write(b)
	}
	return nil
}
