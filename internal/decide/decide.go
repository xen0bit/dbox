// Package decide is dbox's handle on the decision model: one shared d1-2B,
// asked with a state and named questions, answered with typed, calibrated
// probabilities in one forward pass.
package decide

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/xen0bit/dbox/internal/d1"
	"github.com/xen0bit/dbox/internal/d1/prompt"
)

// Model answers decision requests.
type Model interface {
	Ask(ctx context.Context, state any, questions map[string]any) (*Answers, error)
}

// Answers are one request's typed answers plus cost.
type Answers struct {
	Raw         map[string]any `json:"answers"`
	InputTokens int            `json:"input_tokens"`
	Seconds     float64        `json:"seconds"`
}

// D1 is the in-process d1-2B.
type D1 struct {
	Opts d1.Options
	once sync.Once
	m    *d1.Model
	err  error
	Load time.Duration
	mu   sync.Mutex // one forward pass at a time
}

// Options returns d1 options from the environment, defaulting to the GPU
// when it is usable (auto falls back to the CPU and says why).
func Options() d1.Options {
	o := d1.OptionsFromEnv()
	if v := os.Getenv("DBOX_D1_DEVICE"); v != "" {
		o.Device = v
	}
	o.Offline = o.Offline || os.Getenv("DBOX_OFFLINE") != ""
	return o
}

// Open loads the model now (it otherwise loads on first Ask).
func (d *D1) Open(ctx context.Context) (*d1.Model, error) {
	d.once.Do(func() {
		t := time.Now()
		d.m, d.err = d1.Open(ctx, d.Opts)
		d.Load = time.Since(t)
	})
	return d.m, d.err
}

// Ask asks questions (an object of name -> question, d1's wire shape) about
// a state.
func (d *D1) Ask(ctx context.Context, state any, questions map[string]any) (*Answers, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	m, err := d.Open(ctx)
	if err != nil {
		return nil, err
	}
	qs, err := prompt.ParseQuestions(normalize(questions))
	if err != nil {
		return nil, err
	}
	r, err := m.Ask(ctx, d1.Request{State: normalize(state), Questions: qs})
	if err != nil {
		return nil, err
	}
	return &Answers{Raw: r.Answers, InputTokens: r.InputTokens, Seconds: r.Seconds}, nil
}

// normalize round-trips v through JSON so Go structs and yaml maps become
// the plain JSON values d1's prompt builder expects (and key order is what
// the encoder gives, sorted, which keeps requests reproducible).
func normalize(v any) any {
	switch v.(type) {
	case nil, string, map[string]any, []any, float64, bool, prompt.Object:
		return v
	}
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("decide: state not JSON: %v", err))
	}
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}
