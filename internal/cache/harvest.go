package cache

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"sort"
	"strings"
)

// Harvesting builds a seed library from opencode's databases (v1: session,
// message, part; v2: session_v2, session_message). Calls are generalized
// into templates; the seed keeps templates, transitions, descriptions and
// requests, never a call's concrete arguments.

// Held reports whether a session is held out of the seed, for evaluation
// (one in ten, by id).
func Held(session string) bool {
	h := fnv.New32a()
	h.Write([]byte(session))
	return h.Sum32()%10 == 0
}

// Event is one thing that happened in a session: a request, or a call.
type Event struct {
	Session string
	Dir     string
	Request string         // a user request (Call empty)
	Tool    string         // the call's tool as opencode named it
	Args    map[string]any // its arguments
	OK      bool           // it completed
	Out     string         // its output (Source.Outputs), clipped
}

// Source reads a corpus database's sessions in order.
type Source struct {
	db      *sql.DB
	v2      bool
	Outputs bool // read calls' outputs too (slower)
}

// OpenSource opens an opencode database read-only.
func OpenSource(path string) (*Source, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&immutable=1")
	if err != nil {
		return nil, err
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name = 'session_v2'`).Scan(&n); err != nil {
		db.Close()
		return nil, err
	}
	return &Source{db: db, v2: n > 0}, nil
}

// Close closes it.
func (s *Source) Close() error { return s.db.Close() }

// Each calls fn for every event, session by session in order.
func (s *Source) Each(ctx context.Context, fn func(Event) error) error {
	var q string
	out := `''`
	if s.Outputs {
		out = `substr(c.value->>'$.state.content[0].text', 1, 6000)`
		if !s.v2 {
			out = `substr(p.data->>'$.state.output', 1, 6000)`
		}
	}
	if s.v2 {
		q = `SELECT m.session_id, s.directory, m.type,
			CASE m.type WHEN 'user' THEN m.data->>'text' END,
			CASE m.type WHEN 'assistant' THEN (SELECT json_group_array(json_object('n', c.value->>'name', 's', c.value->>'$.state.status', 'i', c.value->'$.state.input', 'o', ` + out + `))
				FROM json_each(m.data->'content') c WHERE c.value->>'type' = 'tool') END
			FROM session_message m JOIN session_v2 s ON s.id = m.session_id
			WHERE m.type IN ('user', 'assistant') ORDER BY m.session_id, m.seq`
	} else {
		q = `SELECT p.session_id, s.directory, CASE WHEN p.data->>'type' = 'text' THEN 'user' ELSE 'assistant' END,
			CASE WHEN p.data->>'type' = 'text' THEN p.data->>'text' END,
			CASE WHEN p.data->>'type' = 'tool' THEN json_array(json_object('n', p.data->>'tool', 's', p.data->>'$.state.status', 'i', p.data->'$.state.input', 'o', ` + out + `)) END
			FROM part p JOIN message m ON m.id = p.message_id JOIN session s ON s.id = p.session_id
			WHERE (p.data->>'type' = 'tool') OR (p.data->>'type' = 'text' AND m.data->>'role' = 'user' AND coalesce(p.data->>'synthetic', 0) = 0)
			ORDER BY p.session_id, p.time_created, p.id`
	}
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var sess, dir, typ string
		var text, calls sql.NullString
		if err := rows.Scan(&sess, &dir, &typ, &text, &calls); err != nil {
			return err
		}
		if typ == "user" {
			if t := strings.TrimSpace(text.String); t != "" {
				if err := fn(Event{Session: sess, Dir: dir, Request: t}); err != nil {
					return err
				}
			}
			continue
		}
		if !calls.Valid {
			continue
		}
		var cs []struct {
			N string         `json:"n"`
			S string         `json:"s"`
			I map[string]any `json:"i"`
			O string         `json:"o"`
		}
		if json.Unmarshal([]byte(calls.String), &cs) != nil {
			continue
		}
		for _, c := range cs {
			if err := fn(Event{Session: sess, Dir: dir, Tool: c.N, Args: c.I, OK: c.S == "completed", Out: c.O}); err != nil {
				return err
			}
		}
	}
	return rows.Err()
}

// ToolName is dbox's name for an opencode tool, or "" for one it does not
// have (grep and glob become bash).
func ToolName(t string) string {
	switch t {
	case "bash", "shell":
		return "bash"
	case "read", "edit", "write", "grep", "glob":
		return t
	}
	return ""
}

// Harvest is a seed being built in memory.
type Harvest struct {
	templates map[string]*htmpl // tool \x00 family \x00 shape
	byID      []*htmpl
	edges     map[[2]int]int
	requests  []hreq
	Calls     int // calls generalized
	Skipped   int // calls of other tools, or failed
	Sessions  int
	Held      int // sessions held out
	// the walk's state
	sess    string
	prev    int
	pending *hreq // the request awaiting its first call
}

type htmpl struct {
	id                  int
	tool, shape, family string
	seen                int
	notes               map[string]int
}

type hreq struct {
	text  string
	first int
}

// NewHarvest starts a seed.
func NewHarvest() *Harvest {
	return &Harvest{templates: map[string]*htmpl{}, edges: map[[2]int]int{}}
}

// Add takes one event; events of held-out sessions are skipped unless all.
func (h *Harvest) Add(e Event, all bool) {
	if e.Session != h.sess {
		h.sess, h.prev, h.pending = e.Session, 0, nil
		h.Sessions++
		if Held(e.Session) {
			h.Held++
		}
	}
	if !all && Held(e.Session) {
		return
	}
	if e.Request != "" {
		h.prev = 0
		h.pending = &hreq{text: clipText(e.Request, 500)}
		return
	}
	tool := ToolName(e.Tool)
	if tool == "" || !e.OK {
		h.Skipped++
		return
	}
	c, ok := Generalize(tool, e.Args, e.Dir)
	if !ok {
		h.Skipped++
		return
	}
	h.Calls++
	k := c.Tool + "\x00" + c.Family + "\x00" + c.Shape
	t := h.templates[k]
	if t == nil {
		t = &htmpl{id: len(h.byID) + 1, tool: c.Tool, shape: c.Shape, family: c.Family, notes: map[string]int{}}
		h.templates[k] = t
		h.byID = append(h.byID, t)
	}
	t.seen++
	if c.Desc != "" && len(t.notes) < 200 {
		t.notes[clipText(c.Desc, 200)]++
	}
	h.edges[[2]int{h.prev, t.id}]++
	h.prev = t.id
	if h.pending != nil {
		h.pending.first = t.id
		h.requests = append(h.requests, *h.pending)
		h.pending = nil
	}
}

// Templates is how many distinct templates it found.
func (h *Harvest) Templates() int { return len(h.byID) }

// Write stores the seed in d (an empty library). Templates seen fewer than
// minSeen times are left out, with their edges.
func (h *Harvest) Write(ctx context.Context, d *DB, minSeen int) (kept int, err error) {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	keep := map[int]bool{0: true}
	ti, err := tx.PrepareContext(ctx, `INSERT INTO template(id, tool, shape, family, seen) VALUES(?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	ni, err := tx.PrepareContext(ctx, `INSERT INTO note(template, text, n) VALUES(?,?,?)`)
	if err != nil {
		return 0, err
	}
	for _, t := range h.byID {
		if t.seen < minSeen {
			continue
		}
		keep[t.id] = true
		kept++
		if _, err := ti.ExecContext(ctx, t.id, t.tool, t.shape, t.family, t.seen); err != nil {
			return 0, err
		}
		// the five most common descriptions
		type kv struct {
			k string
			n int
		}
		var ns []kv
		for k, n := range t.notes {
			ns = append(ns, kv{k, n})
		}
		sort.Slice(ns, func(i, j int) bool { return ns[i].n > ns[j].n || ns[i].n == ns[j].n && ns[i].k < ns[j].k })
		for i, n := range ns {
			if i == 5 {
				break
			}
			if _, err := ni.ExecContext(ctx, t.id, n.k, n.n); err != nil {
				return 0, err
			}
		}
	}
	ei, err := tx.PrepareContext(ctx, `INSERT INTO edge(prev, next, n) VALUES(?,?,?)`)
	if err != nil {
		return 0, err
	}
	for e, n := range h.edges {
		if keep[e[0]] && keep[e[1]] {
			if _, err := ei.ExecContext(ctx, e[0], e[1], n); err != nil {
				return 0, err
			}
		}
	}
	ri, err := tx.PrepareContext(ctx, `INSERT INTO request(id, text, first) VALUES(?,?,?)`)
	if err != nil {
		return 0, err
	}
	fi, err := tx.PrepareContext(ctx, `INSERT INTO request_fts(rowid, text) VALUES(?,?)`)
	if err != nil {
		return 0, err
	}
	for i, r := range h.requests {
		if !keep[r.first] {
			continue
		}
		if _, err := ri.ExecContext(ctx, i+1, r.text, r.first); err != nil {
			return 0, err
		}
		if _, err := fi.ExecContext(ctx, i+1, r.text); err != nil {
			return 0, err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES('kind', 'seed'), ('calls', ?), ('templates', ?), ('kept', ?)`,
		fmt.Sprint(h.Calls), fmt.Sprint(len(h.byID)), fmt.Sprint(kept)); err != nil {
		return 0, err
	}
	return kept, tx.Commit()
}
