package agent

import (
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// Oracle stands in for the LLM on chosen templates, to measure what a
// stronger LLM would change without swapping models (exp E2). Entries are
// written ahead of time by a stronger model (Claude) per task prompt.
type Oracle struct {
	Roles map[string]bool        // LLM template names the oracle answers
	Tasks map[string]OracleEntry // by exact prompt
}

// OracleEntry is what the stronger model would write for one task.
type OracleEntry struct {
	ID       string   `yaml:"id"`
	Prompt   string   `yaml:"prompt"`
	Commands []string `yaml:"commands"` // propose: the k-th command of the turn
	Block    string   `yaml:"block"`    // write_block: replacement lines
	Reply    string   `yaml:"reply"`    // write_reply
}

// LoadOracle reads a multi-document YAML of entries.
func LoadOracle(path string, roles []string) (*Oracle, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	o := &Oracle{Roles: map[string]bool{}, Tasks: map[string]OracleEntry{}}
	for _, r := range roles {
		o.Roles[strings.TrimSpace(r)] = true
	}
	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)
	for {
		var e OracleEntry
		if err := dec.Decode(&e); err != nil {
			if err.Error() == "EOF" {
				break
			}
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		o.Tasks[strings.TrimSpace(e.Prompt)] = e
	}
	return o, nil
}

// text answers template name for the turn, if the oracle covers it.
func (o *Oracle) text(name string, ts *turnState) (string, bool) {
	if o == nil || !o.Roles[name] {
		return "", false
	}
	e, ok := o.Tasks[strings.TrimSpace(ts.task)]
	if !ok {
		return "", false
	}
	switch name {
	case "propose":
		if len(e.Commands) == 0 {
			return "", false
		}
		k := 0
		for _, s := range ts.steps {
			if s.Action == "run_command" && s.Text != "(none)" {
				k++
			}
		}
		return e.Commands[min(k, len(e.Commands)-1)], true
	case "write_block":
		return e.Block, e.Block != ""
	case "write_reply":
		return e.Reply, e.Reply != ""
	}
	return "", false
}
