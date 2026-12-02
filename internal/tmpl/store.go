package tmpl

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// Origin records where a learned snippet came from.
type Origin struct {
	Task    string    `yaml:"task" json:"task"`
	Text    string    `yaml:"text" json:"text"` // the LLM-written text it was induced from
	Created time.Time `yaml:"created" json:"created"`
	Session string    `yaml:"session,omitempty" json:"session,omitempty"`
	// Sources the decision model could read when the text was written
	// (clipped): what round trips are re-run against when generalising.
	Sources map[string]string `yaml:"sources,omitempty" json:"sources,omitempty"`
}

// Stats count a learned snippet's use; low-yield ones are retired.
type Stats struct {
	Picked int `yaml:"picked" json:"picked"` // chosen by pick
	Used   int `yaml:"used" json:"used"`     // its text was executed / replied
	Worked int `yaml:"worked" json:"worked"` // the step succeeded (exit 0 / reply accepted)
}

// Store is a directory of learned snippet libraries (learned/<library>.yaml)
// that grows as dbox works. It is kept apart from the hand-written
// templates so a run can start from an empty store, a frozen copy, or a
// shared one.
type Store struct {
	Dir  string
	mu   sync.Mutex
	libs map[string]*Library
}

// OpenStore loads (or creates) a store directory.
func OpenStore(dir string) (*Store, error) {
	st := &Store{Dir: dir, libs: map[string]*Library{}}
	if dir == "" {
		return st, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.yaml"))
	for _, f := range files {
		l := &Library{}
		if err := readYAML(f, l); err != nil {
			return nil, err
		}
		l.Path = f
		st.libs[l.Name] = l
	}
	return st, nil
}

// Snippets returns a library's learned snippets.
func (st *Store) Snippets(lib string) []Snippet {
	st.mu.Lock()
	defer st.mu.Unlock()
	if l := st.libs[lib]; l != nil {
		return append([]Snippet(nil), l.Snippets...)
	}
	return nil
}

// Count is the number of learned snippets across libraries.
func (st *Store) Count() int {
	st.mu.Lock()
	defer st.mu.Unlock()
	n := 0
	for _, l := range st.libs {
		n += len(l.Snippets)
	}
	return n
}

// Add appends a learned snippet and saves the library.
func (st *Store) Add(lib string, s Snippet) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	l := st.libs[lib]
	if l == nil {
		l = &Library{Name: lib, Note: "Learned: induced from LLM-written text that worked, admitted by round trip."}
		st.libs[lib] = l
	}
	for _, x := range l.Snippets {
		if x.Template == s.Template {
			return fmt.Errorf("already learned: %s", s.Template)
		}
	}
	if s.ID == "" {
		s.ID = fmt.Sprintf("learned_%s_%03d", lib, len(l.Snippets)+1)
	}
	s.Learned = true
	if s.Stats == nil {
		s.Stats = &Stats{}
	}
	l.Snippets = append(l.Snippets, s)
	return st.save(l)
}

// Replace swaps a learned snippet (by id) for a new version and saves.
func (st *Store) Replace(lib, id string, s Snippet) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	l := st.libs[lib]
	if l == nil {
		return fmt.Errorf("no learned library %s", lib)
	}
	for i := range l.Snippets {
		if l.Snippets[i].ID == id {
			s.ID, s.Learned = id, true
			if s.Stats == nil {
				s.Stats = l.Snippets[i].Stats
			}
			l.Snippets[i] = s
			return st.save(l)
		}
	}
	return fmt.Errorf("no learned snippet %s", id)
}

// Record updates a learned snippet's stats (no-op for hand-written ones).
func (st *Store) Record(lib, id string, picked, used, worked bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	l := st.libs[lib]
	if l == nil {
		return
	}
	for i := range l.Snippets {
		s := &l.Snippets[i]
		if s.ID != id {
			continue
		}
		if s.Stats == nil {
			s.Stats = &Stats{}
		}
		if picked {
			s.Stats.Picked++
		}
		if used {
			s.Stats.Used++
		}
		if worked {
			s.Stats.Worked++
		}
		// retire snippets that keep failing
		if s.Stats.Used >= 4 && float64(s.Stats.Worked)/float64(s.Stats.Used) < 0.3 {
			s.Hidden = true
		}
		_ = st.save(l)
		return
	}
}

func (st *Store) save(l *Library) error {
	if st.Dir == "" {
		return nil
	}
	sort.SliceStable(l.Snippets, func(i, j int) bool { return l.Snippets[i].ID < l.Snippets[j].ID })
	b, err := yaml.Marshal(l)
	if err != nil {
		return err
	}
	p := filepath.Join(st.Dir, l.Name+".yaml")
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, []byte("# Learned snippets (dbox grow). Edit freely: hide, reword `when`/asks, delete.\n"+string(b)), 0o644); err != nil {
		return err
	}
	l.Path = p
	return os.Rename(tmp, p)
}

// Library returns hand-written plus learned snippets for a library name.
func (s *Set) Library(name string, st *Store) *Library {
	base := s.Libraries[name]
	var learned []Snippet
	if st != nil {
		learned = st.Snippets(name)
	}
	if base == nil && len(learned) == 0 {
		return nil
	}
	out := &Library{Name: name}
	if base != nil {
		out.Note, out.Path = base.Note, base.Path
		out.Snippets = append(out.Snippets, base.Snippets...)
	}
	out.Snippets = append(out.Snippets, learned...)
	return out
}

// Copy copies a store directory (to freeze or fork a store).
func CopyStore(from, to string) error {
	if err := os.MkdirAll(to, 0o755); err != nil {
		return err
	}
	files, _ := filepath.Glob(filepath.Join(from, "*.yaml"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(to, filepath.Base(f)), b, 0o644); err != nil {
			return err
		}
	}
	return nil
}

var _ = strings.TrimSpace
