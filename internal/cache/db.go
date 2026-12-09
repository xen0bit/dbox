package cache

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/xen0bit/dbox/internal/tools"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// The library is one SQLite file. A project's library (library.db, the
// calls made in this project, with their concrete arguments) is opened with
// the seed (seed.db, templates and transitions harvested from earlier
// sessions elsewhere, without arguments) attached as "seed".
const schema = `
CREATE TABLE IF NOT EXISTS template(
	id        INTEGER PRIMARY KEY,
	tool      TEXT NOT NULL,
	shape     TEXT NOT NULL,
	family    TEXT NOT NULL,
	category  INTEGER NOT NULL DEFAULT 0,
	seen      INTEGER NOT NULL DEFAULT 0,
	shown     INTEGER NOT NULL DEFAULT 0,
	taken     INTEGER NOT NULL DEFAULT 0,
	edited    INTEGER NOT NULL DEFAULT 0,
	last_used INTEGER NOT NULL DEFAULT 0,
	UNIQUE(tool, family, shape));
CREATE INDEX IF NOT EXISTS template_family ON template(family);
-- how often next followed prev in a turn (prev 0: the turn's first call)
CREATE TABLE IF NOT EXISTS edge(prev INTEGER, next INTEGER, n INTEGER NOT NULL, PRIMARY KEY(prev, next)) WITHOUT ROWID;
-- descriptions given with a template's calls (bash), most common first
CREATE TABLE IF NOT EXISTS note(template INTEGER, text TEXT, n INTEGER NOT NULL, PRIMARY KEY(template, text)) WITHOUT ROWID;
-- concrete calls (project libraries only)
CREATE TABLE IF NOT EXISTS instance(
	id        INTEGER PRIMARY KEY,
	template  INTEGER NOT NULL,
	args      TEXT NOT NULL,
	vals      TEXT NOT NULL,
	seen      INTEGER NOT NULL DEFAULT 0,
	last_used INTEGER NOT NULL DEFAULT 0,
	UNIQUE(template, args));
-- user requests and the first call made for them
CREATE TABLE IF NOT EXISTS request(id INTEGER PRIMARY KEY, text TEXT NOT NULL, first INTEGER NOT NULL);
CREATE VIRTUAL TABLE IF NOT EXISTS request_fts USING fts5(text, content='request', content_rowid='id');
CREATE TABLE IF NOT EXISTS category(id INTEGER PRIMARY KEY, parent INTEGER NOT NULL DEFAULT 0, name TEXT UNIQUE, yes TEXT, no TEXT);
CREATE TABLE IF NOT EXISTS meta(key TEXT PRIMARY KEY, value TEXT);
`

// DB is an open library.
type DB struct {
	db   *sql.DB
	seed bool // a seed is attached
}

// Open opens (creating) the library at path; seed, when not "", is
// attached read-only.
func Open(path, seed string) (*DB, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // one connection: the attached seed is per connection
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("library %s: %w", path, err)
	}
	d := &DB{db: db}
	if seed != "" {
		if _, err := db.Exec(`ATTACH DATABASE ? AS seed`, "file:"+seed+"?mode=ro"); err != nil {
			db.Close()
			return nil, fmt.Errorf("seed %s: %w", seed, err)
		}
		d.seed = true
	}
	return d, nil
}

// Close closes it.
func (d *DB) Close() error { return d.db.Close() }

// SQL is the underlying database.
func (d *DB) SQL() *sql.DB { return d.db }

// Template is one row of template.
type Template struct {
	ID       int64
	Seed     bool // from the seed
	Tool     string
	Shape    string
	Family   string
	Category int64
	Seen     int
	Shown    int
	Taken    int
	Edited   int
}

// Count is how many templates the library knows (its own and the seed's).
func (d *DB) Count(ctx context.Context) (own, seed int) {
	d.db.QueryRowContext(ctx, `SELECT count(*) FROM template`).Scan(&own)
	if d.seed {
		d.db.QueryRowContext(ctx, `SELECT count(*) FROM seed.template`).Scan(&seed)
	}
	return
}

// Observe records a call made in this project: its template, the concrete
// call, and the transition from prev (0: the turn's first call). It returns
// the template's id.
func (d *DB) Observe(ctx context.Context, c Call, args map[string]any, prev int64) (int64, error) {
	if !Cacheable(c.Tool, args) {
		return prev, nil
	}
	now := time.Now().Unix()
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var id int64
	err = tx.QueryRowContext(ctx, `INSERT INTO template(tool, shape, family, seen, last_used) VALUES(?,?,?,1,?)
		ON CONFLICT(tool, family, shape) DO UPDATE SET seen = seen + 1, last_used = excluded.last_used RETURNING id`,
		c.Tool, c.Shape, c.Family, now).Scan(&id)
	if err != nil {
		return 0, err
	}
	ab, _ := json.Marshal(args)
	vb, _ := json.Marshal(c.Values)
	if _, err := tx.ExecContext(ctx, `INSERT INTO instance(template, args, vals, seen, last_used) VALUES(?,?,?,1,?)
		ON CONFLICT(template, args) DO UPDATE SET seen = seen + 1, last_used = excluded.last_used`, id, string(ab), string(vb), now); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO edge(prev, next, n) VALUES(?,?,1) ON CONFLICT(prev, next) DO UPDATE SET n = n + 1`, prev, id); err != nil {
		return 0, err
	}
	if c.Desc != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO note(template, text, n) VALUES(?,?,1) ON CONFLICT(template, text) DO UPDATE SET n = n + 1`, id, c.Desc); err != nil {
			return 0, err
		}
	}
	return id, tx.Commit()
}

// EditTemplate is the project's template for an edit of a file kind, made
// on demand for a span offer before the edit has been learned.
func (d *DB) EditTemplate(ctx context.Context, path string) (Template, error) {
	fam := "edit " + kind(path)
	shape := holeOpen + "path" + holeClose
	var t Template
	err := d.db.QueryRowContext(ctx, `SELECT id, tool, shape, family, category, seen, shown, taken, edited
		FROM template WHERE tool = 'edit' AND family = ? AND shape = ?`, fam, shape).Scan(
		&t.ID, &t.Tool, &t.Shape, &t.Family, &t.Category, &t.Seen, &t.Shown, &t.Taken, &t.Edited)
	if err == sql.ErrNoRows {
		err = d.db.QueryRowContext(ctx, `INSERT INTO template(tool, shape, family) VALUES('edit', ?, ?)
			ON CONFLICT(tool, family, shape) DO UPDATE SET family = excluded.family
			RETURNING id, tool, shape, family, category, seen, shown, taken, edited`, shape, fam).Scan(
			&t.ID, &t.Tool, &t.Shape, &t.Family, &t.Category, &t.Seen, &t.Shown, &t.Taken, &t.Edited)
	}
	return t, err
}

// Unlearn removes one call a turn added: the instance, the template's seen
// count and the transition. Used when the turn ended stuck, so a flailing
// exploration does not teach the library.
func (d *DB) Unlearn(ctx context.Context, id int64, args map[string]any, prev int64) error {
	if id == 0 {
		return nil
	}
	ab, _ := json.Marshal(args)
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT seen FROM instance WHERE template = ? AND args = ?`, id, string(ab)).Scan(&n); err == nil {
		if n <= 1 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM instance WHERE template = ? AND args = ?`, id, string(ab)); err != nil {
				return err
			}
		} else if _, err := tx.ExecContext(ctx, `UPDATE instance SET seen = seen - 1 WHERE template = ? AND args = ?`, id, string(ab)); err != nil {
			return err
		}
	}
	var seen int
	if err := tx.QueryRowContext(ctx, `SELECT seen FROM template WHERE id = ?`, id).Scan(&seen); err == nil {
		if seen <= 1 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM edge WHERE prev = ? OR next = ?`, id, id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM template WHERE id = ?`, id); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `UPDATE template SET seen = seen - 1 WHERE id = ?`, id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE edge SET n = n - 1 WHERE prev = ? AND next = ?`, prev, id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM edge WHERE prev = ? AND next = ? AND n <= 0`, prev, id); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// AddRequest remembers a request and the first call made for it.
func (d *DB) AddRequest(ctx context.Context, text string, first int64) error {
	text = clipText(text, 500)
	r, err := d.db.ExecContext(ctx, `INSERT INTO request(text, first) VALUES(?, ?)`, text, first)
	if err != nil {
		return err
	}
	id, _ := r.LastInsertId()
	_, err = d.db.ExecContext(ctx, `INSERT INTO request_fts(rowid, text) VALUES(?, ?)`, id, text)
	return err
}

// Count of a suggestion's fate.
const (
	FateShown  = "shown"
	FateTaken  = "taken"
	FateEdited = "edited"
)

// Mark counts a suggestion's fate on its project template (a seed template
// is copied into the project first).
func (d *DB) Mark(ctx context.Context, t Template, fate string) error {
	id := t.ID
	if t.Seed {
		if err := d.db.QueryRowContext(ctx, `INSERT INTO template(tool, shape, family, category) VALUES(?,?,?,?)
			ON CONFLICT(tool, family, shape) DO UPDATE SET category = excluded.category RETURNING id`, t.Tool, t.Shape, t.Family, t.Category).Scan(&id); err != nil {
			return err
		}
	}
	col := map[string]string{FateShown: "shown", FateTaken: "taken", FateEdited: "edited"}[fate]
	if col == "" {
		return fmt.Errorf("unknown fate %q", fate)
	}
	_, err := d.db.ExecContext(ctx, `UPDATE template SET `+col+` = `+col+` + 1 WHERE id = ?`, id)
	return err
}

func clipText(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		s = strings.ToValidUTF8(s[:n], "")
	}
	return s
}

// Fate is how often a template's calls were offered and taken (as offered
// or changed) in this project.
func (d *DB) Fate(ctx context.Context, t Template) (shown, taken int) {
	d.db.QueryRowContext(ctx, `SELECT shown, taken + edited FROM template WHERE tool = ? AND family = ? AND shape = ?`,
		t.Tool, t.Family, t.Shape).Scan(&shown, &taken)
	return
}

// Cacheable: a call worth learning and offering. A command sent to the
// background tells nothing by its exit code (it is 0 even when the
// program fails at once); a multi-line script is written for one moment.
func Cacheable(tool string, args map[string]any) bool {
	if tool != "bash" {
		return true
	}
	cmd, _ := args["command"].(string)
	cmd = strings.TrimSpace(cmd)
	if strings.Contains(cmd, "\n") {
		return false
	}
	return !tools.Backgrounds(cmd)
}
