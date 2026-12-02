package tmpl

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"strings"
	"text/template"

	"gopkg.in/yaml.v3"

	"github.com/xen0bit/dbox/internal/d1/prompt"
	"github.com/xen0bit/dbox/internal/llm"
)

// Views are the named data code exposes to templates (see templates/views.md).
type Views map[string]any

// With returns a copy of v with extra entries.
func (v Views) With(kv ...any) Views {
	out := make(Views, len(v)+len(kv)/2)
	for k, x := range v {
		out[k] = x
	}
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i].(string)] = kv[i+1]
	}
	return out
}

// Request is a rendered decision request.
type Request struct {
	Node      string         `json:"node"` // node@version
	DefHash   string         `json:"def_hash"`
	State     prompt.Object  `json:"state"`
	Questions map[string]any `json:"questions"`
	Hash      string         `json:"request_hash"`
}

// MarshalJSON keeps the state's field order.
func (r Request) MarshalJSON() ([]byte, error) {
	st, err := prompt.PythonJSON(r.State, -1)
	if err != nil {
		return nil, err
	}
	q, _ := json.Marshal(r.Questions)
	return []byte(fmt.Sprintf(`{"node":%q,"def_hash":%q,"request_hash":%q,"state":%s,"questions":%s}`, r.Node, r.DefHash, r.Hash, st, q)), nil
}

// plainViews converts every view to plain JSON values (maps, lists,
// strings, numbers), so templates address fields by their JSON names - the
// same names the trace records.
func plainViews(v Views) Views {
	out := make(Views, len(v))
	for k, x := range v {
		out[k] = jsonable(x)
	}
	return out
}

// Render builds a node's request from views.
func (n *Node) Render(v Views) (*Request, error) {
	v = plainViews(v)
	st, err := renderNode(&n.State, v, !n.KeepEmpty)
	if err != nil {
		return nil, fmt.Errorf("%s state: %w", n.ID(), err)
	}
	obj, ok := st.(prompt.Object)
	if !ok {
		return nil, fmt.Errorf("%s: state must be a mapping", n.ID())
	}
	qv, err := renderNode(&n.Questions, v, true)
	if err != nil {
		return nil, fmt.Errorf("%s questions: %w", n.ID(), err)
	}
	qs := map[string]any{}
	qo, ok := qv.(prompt.Object)
	if !ok {
		return nil, fmt.Errorf("%s: questions must be a mapping", n.ID())
	}
	for _, m := range qo {
		qs[m.Key] = plain(m.Value)
	}
	if len(qs) == 0 {
		return nil, fmt.Errorf("%s: no questions", n.ID())
	}
	r := &Request{Node: n.ID(), DefHash: n.DefHash, State: obj, Questions: qs}
	b, _ := r.MarshalJSON()
	r.Hash = hash(b)
	return r, nil
}

// plain turns ordered Objects back into maps (question definitions do not
// depend on key order, and d1's parser wants plain JSON values).
func plain(v any) any {
	switch x := v.(type) {
	case prompt.Object:
		m := map[string]any{}
		for _, mem := range x {
			m[mem.Key] = plain(mem.Value)
		}
		return m
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = plain(e)
		}
		return out
	}
	return v
}

var rawRE = regexp.MustCompile(`^\s*\{\{\s*\.([A-Za-z_][\w.]*)\s*\}\}\s*$`)

// renderNode renders a YAML value against views:
//   - a string that is exactly {{ .path }} inserts the view's raw value
//     (objects stay objects);
//   - any other string with {{ is a text/template, rendered to a string;
//   - a mapping with `$each: path` expands one entry per item of the list at
//     path, keyed by the rendered `$key`, with the item available as .it;
//   - empty values are dropped when omitEmpty.
func renderNode(n *yaml.Node, v Views, omitEmpty bool) (any, error) {
	switch n.Kind {
	case 0:
		return nil, nil
	case yaml.DocumentNode:
		if len(n.Content) == 0 {
			return nil, nil
		}
		return renderNode(n.Content[0], v, omitEmpty)
	case yaml.AliasNode:
		return renderNode(n.Alias, v, omitEmpty)
	case yaml.MappingNode:
		var each, key *yaml.Node
		var body []*yaml.Node
		for i := 0; i+1 < len(n.Content); i += 2 {
			switch n.Content[i].Value {
			case "$each":
				each = n.Content[i+1]
			case "$key":
				key = n.Content[i+1]
			default:
				body = append(body, n.Content[i], n.Content[i+1])
			}
		}
		if each != nil {
			return renderEach(each, key, body, v, omitEmpty)
		}
		obj := prompt.Object{}
		for i := 0; i+1 < len(body); i += 2 {
			val, err := renderNode(body[i+1], v, omitEmpty)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", body[i].Value, err)
			}
			if omitEmpty && empty(val) {
				continue
			}
			obj = append(obj, prompt.Member{Key: body[i].Value, Value: val})
		}
		return obj, nil
	case yaml.SequenceNode:
		out := []any{}
		for _, c := range n.Content {
			val, err := renderNode(c, v, omitEmpty)
			if err != nil {
				return nil, err
			}
			if omitEmpty && empty(val) {
				continue
			}
			out = append(out, val)
		}
		return out, nil
	case yaml.ScalarNode:
		if n.Tag == "!!str" || n.Style != 0 || strings.Contains(n.Value, "{{") {
			return renderString(n.Value, v)
		}
		var x any
		if err := n.Decode(&x); err != nil {
			return nil, err
		}
		return x, nil
	}
	return nil, fmt.Errorf("unsupported yaml node kind %d", n.Kind)
}

func renderEach(each, key *yaml.Node, body []*yaml.Node, v Views, omitEmpty bool) (any, error) {
	items, ok := lookup(v, strings.TrimPrefix(strings.Trim(strings.TrimSpace(each.Value), "{} "), "."))
	if !ok {
		return prompt.Object{}, nil
	}
	list := toList(items)
	if key == nil {
		return nil, fmt.Errorf("$each needs a $key")
	}
	obj := prompt.Object{}
	for _, it := range list {
		iv := v.With("it", it)
		k, err := renderString(key.Value, iv)
		if err != nil {
			return nil, err
		}
		inner := &yaml.Node{Kind: yaml.MappingNode, Content: body}
		val, err := renderNode(inner, iv, omitEmpty)
		if err != nil {
			return nil, err
		}
		obj = append(obj, prompt.Member{Key: fmt.Sprint(k), Value: val})
	}
	return obj, nil
}

func toList(x any) []any {
	rv := reflect.ValueOf(x)
	if rv.Kind() != reflect.Slice {
		return nil
	}
	out := make([]any, rv.Len())
	for i := range out {
		out[i] = rv.Index(i).Interface()
	}
	return out
}

func renderString(s string, v Views) (any, error) {
	if !strings.Contains(s, "{{") {
		return s, nil
	}
	if m := rawRE.FindStringSubmatch(s); m != nil {
		x, _ := lookup(v, m[1])
		return jsonable(x), nil
	}
	t, err := template.New("").Funcs(Funcs).Option("missingkey=zero").Parse(s)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	if err := t.Execute(&b, map[string]any(v)); err != nil {
		return nil, err
	}
	return strings.ReplaceAll(b.String(), "<no value>", ""), nil
}

// jsonable converts Go values (structs, typed slices) to plain JSON values so
// d1 sees exactly what the trace records.
func jsonable(x any) any {
	switch x.(type) {
	case nil, string, bool, float64, prompt.Object:
		return x
	case int:
		return float64(x.(int))
	}
	b, err := json.Marshal(x)
	if err != nil {
		return fmt.Sprint(x)
	}
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

func lookup(v Views, path string) (any, bool) {
	var cur any = map[string]any(v)
	for _, p := range strings.Split(path, ".") {
		switch m := cur.(type) {
		case map[string]any:
			x, ok := m[p]
			if !ok {
				return nil, false
			}
			cur = x
		case Views:
			x, ok := m[p]
			if !ok {
				return nil, false
			}
			cur = x
		default:
			rv := reflect.ValueOf(cur)
			if rv.Kind() == reflect.Pointer {
				rv = rv.Elem()
			}
			switch rv.Kind() {
			case reflect.Struct:
				f := rv.FieldByName(p)
				if !f.IsValid() {
					return nil, false
				}
				cur = f.Interface()
			case reflect.Map:
				f := rv.MapIndex(reflect.ValueOf(p))
				if !f.IsValid() {
					return nil, false
				}
				cur = f.Interface()
			default:
				return nil, false
			}
		}
	}
	return cur, true
}

func empty(x any) bool {
	if x == nil {
		return true
	}
	switch y := x.(type) {
	case string:
		return strings.TrimSpace(y) == ""
	case prompt.Object:
		return len(y) == 0
	}
	rv := reflect.ValueOf(x)
	switch rv.Kind() {
	case reflect.Slice, reflect.Map:
		return rv.Len() == 0
	}
	return false
}

// Funcs are the helpers templates may use.
var Funcs = template.FuncMap{
	"tail": func(n int, s string) string { // last n lines
		l := strings.Split(strings.TrimRight(s, "\n"), "\n")
		if len(l) > n {
			return fmt.Sprintf("[%d earlier lines omitted]\n", len(l)-n) + strings.Join(l[len(l)-n:], "\n")
		}
		return strings.Join(l, "\n")
	},
	"head": func(n int, s string) string { // first n lines
		l := strings.Split(strings.TrimRight(s, "\n"), "\n")
		if len(l) > n {
			return strings.Join(l[:n], "\n") + fmt.Sprintf("\n[%d more lines omitted]", len(l)-n)
		}
		return strings.Join(l, "\n")
	},
	"trunc": func(n int, s string) string {
		if len(s) > n {
			return s[:n] + "…"
		}
		return s
	},
	"numbered": func(s string) string { // prefix 1-based line numbers
		l := strings.Split(strings.TrimRight(s, "\n"), "\n")
		w := len(fmt.Sprint(len(l)))
		for i := range l {
			l[i] = fmt.Sprintf("%*d| %s", w, i+1, l[i])
		}
		return strings.Join(l, "\n")
	},
	"json": func(x any) string { b, _ := json.Marshal(x); return string(b) },
	"join": func(sep string, xs any) string {
		var s []string
		for _, x := range toList(xs) {
			s = append(s, fmt.Sprint(x))
		}
		return strings.Join(s, sep)
	},
	"default": func(d, x any) any {
		if empty(x) {
			return d
		}
		return x
	},
	"lower": strings.ToLower,
	"upper": strings.ToUpper,
	"trim":  strings.TrimSpace,
}

// Render builds an LLM prompt (ChatML, LFM3's template) from views.
func (l *LLM) Render(v Views) (string, error) {
	v = plainViews(v)
	msgs, err := renderMessages(l.Messages, v)
	if err != nil {
		return "", fmt.Errorf("%s: %w", l.ID(), err)
	}
	pre, err := renderString(l.Prefill, v)
	if err != nil {
		return "", err
	}
	return llm.ChatML(msgs, l.Think, fmt.Sprint(pre)), nil
}

func renderMessages(ms []Message, v Views) ([]llm.Message, error) {
	var out []llm.Message
	for _, m := range ms {
		if m.Each != "" {
			items, _ := lookup(v, strings.TrimPrefix(m.Each, "."))
			for _, it := range toList(items) {
				sub, err := renderMessages(m.Messages, v.With("it", it))
				if err != nil {
					return nil, err
				}
				out = append(out, sub...)
			}
			continue
		}
		c, err := renderString(m.Content, v)
		if err != nil {
			return nil, err
		}
		if s := fmt.Sprint(c); strings.TrimSpace(s) != "" || m.Role == "assistant" {
			out = append(out, llm.Message{Role: m.Role, Content: s})
		}
	}
	return out, nil
}

// ---- readout ----

// Outcome is one question's readout.
type Outcome struct {
	Type    string             `json:"type"`
	Outcome string             `json:"outcome"`         // choice: option|unsure; noul: yes|no|unsure; read: ok|weak|absent
	Value   any                `json:"value,omitempty"` // choice: option; noul: P(yes); read: text/number
	Prob    float64            `json:"prob"`            // confidence of the value
	Probs   map[string]float64 `json:"probs,omitempty"`
	Path    string             `json:"path,omitempty"` // read: which state field it came from
	Span    []int              `json:"span,omitempty"`
}

// Read applies the node's readout rules (and fitted calibration) to raw
// answers. Rules may be keyed by question name or "*" for every question.
func (n *Node) Read(answers map[string]any) map[string]Outcome {
	out := map[string]Outcome{}
	for name, raw := range answers {
		a, _ := raw.(map[string]any)
		rule, ok := n.Readout[name]
		if !ok {
			rule = n.Readout["*"]
		}
		cal := n.Calibration[name]
		out[name] = readOne(a, rule, cal)
	}
	return out
}

func readOne(a map[string]any, r Readout, cal QuestionCal) Outcome {
	typ, _ := a["type"].(string)
	o := Outcome{Type: typ}
	switch typ {
	case "choice":
		ps := map[string]float64{}
		if m, ok := a["probabilities"].(map[string]any); ok {
			for k, v := range m {
				ps[k], _ = v.(float64)
			}
		}
		ps = temper(ps, cal.Temperature)
		best, bp := "", -1.0
		for k, p := range ps {
			if p > bp || (p == bp && k < best) {
				best, bp = k, p
			}
		}
		o.Probs, o.Value, o.Prob = ps, best, bp
		o.Outcome = best
		if r.MinProb > 0 && bp < r.MinProb {
			o.Outcome = "unsure"
		}
	case "noul":
		p, _ := a["noul"].(float64)
		if cal.Temperature > 0 && cal.Temperature != 1 {
			t := temper(map[string]float64{"y": p, "n": 1 - p}, cal.Temperature)
			p = t["y"]
		}
		o.Value, o.Prob = p, p
		yes, no := r.YesAbove, r.NoBelow
		if yes == 0 {
			yes = 0.5
		}
		if no == 0 {
			no = yes
		}
		switch {
		case p > yes:
			o.Outcome = "yes"
		case p < no:
			o.Outcome = "no"
		default:
			o.Outcome = "unsure"
		}
	case "text", "number", "date":
		found, _ := a["found"].(float64)
		sp, _ := a["span_prob"].(float64)
		o.Value, o.Prob = a[typ], sp
		if p, ok := a["path"].(string); ok {
			o.Path = p
		}
		if s, ok := a["span"].([]any); ok && len(s) == 2 {
			f0, _ := s[0].(float64)
			f1, _ := s[1].(float64)
			o.Span = []int{int(f0), int(f1)}
		} else if s, ok := a["span"].([]int); ok {
			o.Span = s
		}
		minFound := r.MinFound
		if minFound == 0 {
			minFound = 0.5
		}
		switch {
		case found < minFound || o.Value == nil:
			o.Outcome = "absent"
		case sp < r.MinSpanProb:
			o.Outcome = "weak"
		default:
			o.Outcome = "ok"
		}
	default:
		o.Outcome = "unknown"
		o.Value = a
	}
	return o
}

// temper applies p^(1/T) and renormalises (T<=0 or 1: unchanged).
func temper(ps map[string]float64, t float64) map[string]float64 {
	if t <= 0 || t == 1 {
		return ps
	}
	out := map[string]float64{}
	var z float64
	for k, p := range ps {
		q := math.Pow(math.Max(p, 1e-12), 1/t)
		out[k] = q
		z += q
	}
	for k := range out {
		out[k] /= z
	}
	return out
}
