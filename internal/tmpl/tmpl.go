// Package tmpl loads dbox's editable surface: every state, question,
// criterion, LLM prompt, grammar, snippet and flow setting the models see
// lives in YAML/GBNF files under templates/, never in Go code.
//
//	templates/
//	  active.yaml               which version of each node / llm template is live
//	  flows/<flow>.yaml         action recipes, thresholds, limits
//	  nodes/<node>/vNN.yaml     decision-model requests (state + questions + readout)
//	  llm/<name>/vNN.yaml       LLM prompts (messages + grammar + sampling)
//	  snippets/<library>.yaml   text shapes with holes (commands, replies, edits)
//	  grammars/<name>.gbnf
//
// A version file is a full record of a request. Once a recorded run uses it,
// it is not edited: a change is a new vNN with `parent` set. DefHash lets
// boards mark runs whose definition has since changed as STALE.
package tmpl

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Node is a decision-model request template.
type Node struct {
	Node        string                 `yaml:"node"`
	Version     string                 `yaml:"version"`
	Parent      string                 `yaml:"parent"`
	Note        string                 `yaml:"note"`
	KeepEmpty   bool                   `yaml:"keep_empty"` // default: drop empty state fields (an empty list reads as a signal)
	State       yaml.Node              `yaml:"state"`
	Questions   yaml.Node              `yaml:"questions"`
	Readout     map[string]Readout     `yaml:"readout"`
	Calibration map[string]QuestionCal `yaml:"calibration"`

	Path    string `yaml:"-"`
	DefHash string `yaml:"-"`
}

// Readout turns one question's answer into a discrete outcome, by logic on
// the answer only.
type Readout struct {
	MinProb     float64 `yaml:"min_prob"`      // choice: below => "unsure"
	YesAbove    float64 `yaml:"yes_above"`     // noul: above => "yes"
	NoBelow     float64 `yaml:"no_below"`      // noul: below => "no"; between => "unsure"
	MinFound    float64 `yaml:"min_found"`     // text/number: below => "absent"
	MinSpanProb float64 `yaml:"min_span_prob"` // text/number: below => "weak", else "ok"
}

// QuestionCal is a fitted post-hoc calibration for one question.
type QuestionCal struct {
	Temperature float64 `yaml:"temperature"` // choice/noul: p^(1/T), renormalised
}

// ID is node@version.
func (n *Node) ID() string { return n.Node + "@" + n.Version }

// LLM is a generative prompt template.
type LLM struct {
	Name        string    `yaml:"name"`
	Version     string    `yaml:"version"`
	Parent      string    `yaml:"parent"`
	Note        string    `yaml:"note"`
	Messages    []Message `yaml:"messages"`
	Think       bool      `yaml:"think"`   // open a reasoning block before the answer
	Prefill     string    `yaml:"prefill"` // text the assistant turn starts with (templated)
	Grammar     string    `yaml:"grammar"` // grammars/<name>.gbnf, or inline GBNF when it contains "::="
	MaxTokens   int       `yaml:"max_tokens"`
	Temperature float64   `yaml:"temperature"`
	Stop        []string  `yaml:"stop"`

	Path    string `yaml:"-"`
	DefHash string `yaml:"-"`
}

// ID is name@version.
func (l *LLM) ID() string { return l.Name + "@" + l.Version }

// Message is one templated chat turn. With `each: <view>` it instead
// expands its `messages` once per item of a list view (the item is .it),
// e.g. one assistant tool call plus one tool response per executed step.
type Message struct {
	Role     string    `yaml:"role"`
	Content  string    `yaml:"content"`
	Each     string    `yaml:"each"`
	Messages []Message `yaml:"messages"`
}

// Library is a set of snippets: shapes of text with holes the decision model
// fills by copying, choosing or handing off.
type Library struct {
	Name     string    `yaml:"library"`
	Note     string    `yaml:"note"`
	Snippets []Snippet `yaml:"snippets"`
	Path     string    `yaml:"-"`
}

// Snippet is one shape, e.g. `rg -n {pattern} {path}`.
type Snippet struct {
	ID       string          `yaml:"id"`
	Template string          `yaml:"template"`
	When     string          `yaml:"when"` // the criterion shown to the decision model
	Holes    map[string]Hole `yaml:"holes"`
	Hidden   bool            `yaml:"hidden"` // never offered (kept for alignment/history)
	// Learned snippets (from a Store) carry where they came from and how
	// they have done.
	Learned bool      `yaml:"learned,omitempty"`
	Origins []*Origin `yaml:"origins,omitempty"`
	Stats   *Stats    `yaml:"stats,omitempty"`
}

// Hole is one gap in a snippet.
type Hole struct {
	Ask       string   `yaml:"ask"`       // the question that finds it
	Default   string   `yaml:"default"`   // used when it is absent
	Quote     bool     `yaml:"quote"`     // shell-quote the value
	Type      string   `yaml:"type"`      // text (default), number, view (from code), llm (new wording)
	View      string   `yaml:"view"`      // for type view: the view's name
	From      []string `yaml:"from"`      // sources it may be copied from (default: flow fill_sources)
	MaxChars  int      `yaml:"max_chars"` // longer copies count as weak (default 160; multiline 4000)
	Multiline bool     `yaml:"multiline"`
}

var holeRE = regexp.MustCompile(`\{([a-z_][a-z0-9_]*)\}`)

// HoleNames lists a snippet's holes in template order.
func (s Snippet) HoleNames() []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range holeRE.FindAllStringSubmatch(s.Template, -1) {
		if !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	return out
}

// Fill substitutes hole values into the template (quoting where asked).
func (s Snippet) Fill(values map[string]string) string {
	return holeRE.ReplaceAllStringFunc(s.Template, func(m string) string {
		name := m[1 : len(m)-1]
		v := values[name]
		if s.Holes[name].Quote {
			v = shQuote(v)
		}
		return v
	})
}

func shQuote(s string) string {
	if s != "" && regexp.MustCompile(`^[A-Za-z0-9_./:=@%+-]+$`).MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Snippet returns a library's snippet by id.
func (l *Library) Snippet(id string) (Snippet, bool) {
	for _, s := range l.Snippets {
		if s.ID == id {
			return s, true
		}
	}
	return Snippet{}, false
}

// Flow is the agent's wiring: which nodes do what, thresholds, limits.
type Flow struct {
	Flow   string `yaml:"flow"`
	Note   string `yaml:"note"`
	Router string `yaml:"router"`
	// FillSources are the default sources a hole may be copied from.
	FillSources []string          `yaml:"fill_sources"`
	Actions     map[string]Action `yaml:"actions"`
	Handoff     Handoff           `yaml:"handoff"`
	Limits      Limits            `yaml:"limits"`
	Path        string            `yaml:"-"`
}

// Action says how one router action is carried out.
type Action struct {
	Does    string `yaml:"does"`    // command | read | edit | reply | done | ask
	Library string `yaml:"library"` // snippet library to compose from
	Pick    string `yaml:"pick"`    // node choosing the snippet
	Fill    string `yaml:"fill"`    // node filling holes
	Verify  string `yaml:"verify"`  // node verifying the composed text ("" = none)
	Locate  string `yaml:"locate"`  // edit: node locating the block to replace
	Write   string `yaml:"write"`   // llm template writing text when composing fails
	Think   string `yaml:"think"`   // llm template thinking before a second copy attempt
	Recall  string `yaml:"recall"`  // node matching the request to learned examples ("" = no recall)
	Choose  string `yaml:"choose"`  // node filling `choose` holes (default choose_item)
}

// Handoff holds the thresholds where the decision model passes to the LLM.
type Handoff struct {
	PickMinProb  float64 `yaml:"pick_min_prob"`
	HoleMinFound float64 `yaml:"hole_min_found"`
	HoleMinSpan  float64 `yaml:"hole_min_span_prob"`
	VerifyYes    float64 `yaml:"verify_yes"`
	Disabled     bool    `yaml:"disabled"` // decision-only mode (no LLM)
	MaxPerTurn   int     `yaml:"max_per_turn"`
	// AltTries / AltMinProb: when the picked snippet cannot be filled, try up
	// to AltTries next-best snippets with pick probability >= AltMinProb.
	AltTries   int     `yaml:"alt_tries"`
	AltMinProb float64 `yaml:"alt_min_prob"`
	// RecallMinProb: a recalled example below this is ignored (default 0.5).
	RecallMinProb float64 `yaml:"recall_min_prob"`
	// LocateMinProb: a located line below this confidence gets a propose-then-relocate.
	LocateMinProb float64 `yaml:"locate_min_prob"`
	// ProposeMinLP: LLM proposals with a lower mean token log-prob count as unsure.
	ProposeMinLP float64 `yaml:"propose_min_logprob"`
}

// Limits bound a turn.
type Limits struct {
	Steps        int `yaml:"steps"`
	OutputLines  int `yaml:"output_lines"`
	OutputChars  int `yaml:"output_chars"`
	HistoryTurns int `yaml:"history_turns"`
	CommandSecs  int `yaml:"command_seconds"`
	FileLines    int `yaml:"file_lines"`
}

// Active maps node / llm names to their live version.
type Active struct {
	Flow  string            `yaml:"flow"`
	Nodes map[string]string `yaml:"nodes"`
	LLM   map[string]string `yaml:"llm"`
}

// Set is a loaded templates directory.
type Set struct {
	Dir       string
	Active    Active
	Nodes     map[string]map[string]*Node // name -> version -> node
	LLMs      map[string]map[string]*LLM
	Libraries map[string]*Library
	Flows     map[string]*Flow
	Grammars  map[string]string
}

// Load reads a templates directory.
func Load(dir string) (*Set, error) {
	s := &Set{Dir: dir, Nodes: map[string]map[string]*Node{}, LLMs: map[string]map[string]*LLM{}, Libraries: map[string]*Library{}, Flows: map[string]*Flow{}, Grammars: map[string]string{}}
	if err := readYAML(filepath.Join(dir, "active.yaml"), &s.Active); err != nil {
		return nil, err
	}
	files, _ := filepath.Glob(filepath.Join(dir, "nodes", "*", "*.yaml"))
	for _, f := range files {
		n := &Node{}
		raw, err := readYAMLRaw(f, n)
		if err != nil {
			return nil, err
		}
		n.Path, n.DefHash = f, hash(raw)
		if want := filepath.Base(filepath.Dir(f)); n.Node != want {
			return nil, fmt.Errorf("%s: node is %q but lives under %q", f, n.Node, want)
		}
		if want := strings.TrimSuffix(filepath.Base(f), ".yaml"); n.Version != want {
			return nil, fmt.Errorf("%s: version is %q but the file is %s.yaml", f, n.Version, want)
		}
		if s.Nodes[n.Node] == nil {
			s.Nodes[n.Node] = map[string]*Node{}
		}
		s.Nodes[n.Node][n.Version] = n
	}
	files, _ = filepath.Glob(filepath.Join(dir, "llm", "*", "*.yaml"))
	for _, f := range files {
		l := &LLM{}
		raw, err := readYAMLRaw(f, l)
		if err != nil {
			return nil, err
		}
		l.Path, l.DefHash = f, hash(raw)
		if s.LLMs[l.Name] == nil {
			s.LLMs[l.Name] = map[string]*LLM{}
		}
		s.LLMs[l.Name][l.Version] = l
	}
	files, _ = filepath.Glob(filepath.Join(dir, "snippets", "*.yaml"))
	for _, f := range files {
		l := &Library{}
		if err := readYAML(f, l); err != nil {
			return nil, err
		}
		l.Path = f
		s.Libraries[l.Name] = l
	}
	files, _ = filepath.Glob(filepath.Join(dir, "flows", "*.yaml"))
	for _, f := range files {
		fl := &Flow{}
		if err := readYAML(f, fl); err != nil {
			return nil, err
		}
		fl.Path = f
		s.Flows[fl.Flow] = fl
	}
	files, _ = filepath.Glob(filepath.Join(dir, "grammars", "*.gbnf"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		s.Grammars[strings.TrimSuffix(filepath.Base(f), ".gbnf")] = string(b)
	}
	return s, nil
}

// Node returns a node by "name" (active version) or "name@version".
func (s *Set) Node(ref string) (*Node, error) {
	name, ver := splitRef(ref)
	if ver == "" {
		ver = s.Active.Nodes[name]
	}
	vs := s.Nodes[name]
	if vs == nil {
		return nil, fmt.Errorf("no node %q under %s/nodes", name, s.Dir)
	}
	if ver == "" {
		ver = latest(keys(vs))
	}
	n := vs[ver]
	if n == nil {
		return nil, fmt.Errorf("node %s has no version %q (have %s)", name, ver, strings.Join(keys(vs), ", "))
	}
	return n, nil
}

// LLM returns an llm template by "name" or "name@version".
func (s *Set) LLM(ref string) (*LLM, error) {
	name, ver := splitRef(ref)
	if ver == "" {
		ver = s.Active.LLM[name]
	}
	vs := s.LLMs[name]
	if vs == nil {
		return nil, fmt.Errorf("no llm template %q under %s/llm", name, s.Dir)
	}
	if ver == "" {
		ver = latest(keys(vs))
	}
	l := vs[ver]
	if l == nil {
		return nil, fmt.Errorf("llm template %s has no version %q", name, ver)
	}
	return l, nil
}

// Flow returns the named flow, or the active one for "".
func (s *Set) Flow(name string) (*Flow, error) {
	if name == "" {
		name = s.Active.Flow
	}
	f := s.Flows[name]
	if f == nil {
		return nil, fmt.Errorf("no flow %q under %s/flows", name, s.Dir)
	}
	return f, nil
}

// Grammar resolves a grammar reference.
func (s *Set) Grammar(ref string) (string, error) {
	if ref == "" || strings.Contains(ref, "::=") {
		return ref, nil
	}
	g, ok := s.Grammars[ref]
	if !ok {
		return "", fmt.Errorf("no grammar %q under %s/grammars", ref, s.Dir)
	}
	return g, nil
}

func splitRef(ref string) (string, string) {
	if i := strings.IndexByte(ref, '@'); i >= 0 {
		return ref[:i], ref[i+1:]
	}
	return ref, ""
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func latest(vs []string) string {
	if len(vs) == 0 {
		return ""
	}
	return vs[len(vs)-1]
}

func readYAML(path string, v any) error {
	_, err := readYAMLRaw(path, v)
	return err
}

func readYAMLRaw(path string, v any) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(v); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return b, nil
}

func hash(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:8])
}

// Hash is a short content hash.
func Hash(b []byte) string { return hash(b) }
