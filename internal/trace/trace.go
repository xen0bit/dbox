// Package trace records everything the melded loop does as JSONL: every
// decision request and its answers, every LLM call, every handoff between
// the two, every executed step with the provenance of its characters, and
// every turn's outcome. Traces are the raw material for `dbox report`,
// `dbox eval` boards and calibration datasets.
package trace

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Record kinds.
const (
	KindNode    = "node"
	KindLLM     = "llm"
	KindHandoff = "handoff"
	KindStep    = "step"
	KindTurn    = "turn"
)

// Record is one line of a trace. Only the fields of its kind are set.
type Record struct {
	Kind    string    `json:"kind"`
	Session string    `json:"session"`
	Turn    int       `json:"turn"`
	Step    int       `json:"step"`
	Time    time.Time `json:"time"`
	MS      float64   `json:"ms,omitempty"`

	// node
	Node        string          `json:"node,omitempty"` // name@version
	DefHash     string          `json:"def_hash,omitempty"`
	RequestHash string          `json:"request_hash,omitempty"`
	Request     json.RawMessage `json:"request,omitempty"` // state + questions, exactly as sent
	Answers     map[string]any  `json:"answers,omitempty"`
	Outcomes    any             `json:"outcomes,omitempty"`
	Tokens      int             `json:"tokens,omitempty"`
	Role        string          `json:"role,omitempty"` // what the call was for: route, pick:shell, fill:search, ...

	// llm
	Template  string  `json:"template,omitempty"`
	Prompt    string  `json:"prompt,omitempty"`
	Text      string  `json:"text,omitempty"`
	GenTokens int     `json:"gen_tokens,omitempty"`
	MeanLP    float64 `json:"mean_logprob,omitempty"`

	// handoff
	Handoff *Handoff `json:"handoff,omitempty"`

	// step
	Action   string `json:"action,omitempty"`
	Snippet  string `json:"snippet,omitempty"`
	Prov     []Prov `json:"prov,omitempty"`
	ExitCode *int   `json:"exit_code,omitempty"`
	Output   string `json:"output,omitempty"`

	// turn
	Task    string `json:"task,omitempty"`
	Reply   string `json:"reply,omitempty"`
	Steps   int    `json:"steps,omitempty"`
	Outcome string `json:"outcome,omitempty"`
	Error   string `json:"error,omitempty"`
}

// Handoff is one pass from the decision model to the LLM (or back).
type Handoff struct {
	Where    string `json:"where"`  // route | pick | hole:<name> | verify | locate | block | reply
	Reason   string `json:"reason"` // low_conf | absent | weak | verify_fail | no_snippet | needs_new_text
	Mode     string `json:"mode"`   // think (LLM plans, decision copies) | write (LLM writes text)
	Template string `json:"template"`
	// Resolved: after the handoff the decision model was confident (think)
	// or the verifier accepted the written text (write).
	Resolved bool `json:"resolved"`
	// CopiedFromLLM: characters the decision model copied out of the LLM's
	// text (think mode's "seamless" handoff).
	CopiedFromLLM int     `json:"copied_from_llm"`
	LLMTokens     int     `json:"llm_tokens"`
	BeforeProb    float64 `json:"before_prob"`
	AfterProb     float64 `json:"after_prob"`
}

// Prov says where a run of characters in composed text came from.
type Prov struct {
	Source string `json:"source"` // literal (snippet text) | copy | default | view | llm | thought (copied from LLM plan)
	Chars  int    `json:"chars"`
	Hole   string `json:"hole,omitempty"`
}

// Writer appends records to a JSONL file and keeps the current turn in
// memory (for /why and /trace).
type Writer struct {
	Session string
	path    string
	mu      sync.Mutex
	f       *os.File
	w       *bufio.Writer
	turn    []Record
	curTurn int
}

// Open creates <dir>/<session>.jsonl. dir "" keeps records in memory only.
func Open(dir, session string) (*Writer, error) {
	w := &Writer{Session: session}
	if dir == "" {
		return w, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	w.path = filepath.Join(dir, session+".jsonl")
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	w.f, w.w = f, bufio.NewWriter(f)
	return w, nil
}

// NewSession is a sortable session id.
func NewSession() string { return time.Now().Format("20060102-150405.000") }

// Path is the trace file ("" when in memory).
func (w *Writer) Path() string { return w.path }

// Add appends a record.
func (w *Writer) Add(r Record) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	r.Session = w.Session
	if r.Time.IsZero() {
		r.Time = time.Now()
	}
	if r.Turn != w.curTurn {
		w.turn, w.curTurn = nil, r.Turn
	}
	w.turn = append(w.turn, r)
	if w.w != nil {
		b, err := json.Marshal(r)
		if err != nil {
			b, _ = json.Marshal(Record{Kind: r.Kind, Error: fmt.Sprintf("unmarshalable record: %v", err)})
		}
		w.w.Write(b)
		w.w.WriteByte('\n')
		w.w.Flush()
	}
}

// Current returns the records of the turn in progress (or the last one).
func (w *Writer) Current() []Record {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]Record(nil), w.turn...)
}

// Close flushes and closes the file.
func (w *Writer) Close() error {
	if w == nil || w.f == nil {
		return nil
	}
	w.w.Flush()
	return w.f.Close()
}

// Read loads every record of trace files.
func Read(paths ...string) ([]Record, error) {
	var out []Record
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			return nil, err
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 64<<20)
		for sc.Scan() {
			var r Record
			if err := json.Unmarshal(sc.Bytes(), &r); err == nil {
				out = append(out, r)
			}
		}
		f.Close()
		if err := sc.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}
