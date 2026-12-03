// Package sandbox is dbox's view of the smolbox VM: one booted guest with the
// user's folder mounted read-only at /mnt/host and a writable copy at /work,
// plus a host-side edit buffer that is the source of truth for every change.
//
// The host folder is never written by the guest. Edits the agent makes go
// through WriteFile (host buffer first, then pushed into /work so commands
// see them); edits commands make inside /work are pulled back by Sync. Diff
// shows the buffer against the host files and Apply writes it to the host,
// only when the user asks.
package sandbox

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/xen0bit/dbox/internal/sandbox/hostfs"
	"github.com/xen0bit/dbox/internal/sandbox/protocol"
	"github.com/xen0bit/dbox/internal/sandbox/vm"
)

// Guest paths.
const (
	HostMount = "/mnt/host"
	WorkDir   = "/work"
	stampFile = "/run/dbox.stamp"
)

// DefaultExclude are directory names left out of /work: heavy, generated, or
// version-control state the agent should not edit.
var DefaultExclude = []string{".git", "node_modules", ".venv", "venv", "__pycache__", ".cache", "target", ".mypy_cache", ".pytest_cache"}

// Config says what to boot and mount.
type Config struct {
	Wasm        string // path to smolbox.wasm; empty: FindWasm()
	HostDir     string // folder to mount; empty: no mount, /work starts empty
	CacheDir    string // wazero compilation cache; empty: none
	Exclude     []string
	MaxBytes    int64 // largest tree copied into /work; 0: 40 MiB
	BootTimeout time.Duration
}

// Workspace is one booted VM plus its edit buffer. Not safe for concurrent
// use; the agent loop is serial.
type Workspace struct {
	s       *vm.Session
	host    string // absolute, symlink-resolved; "" when nothing is mounted
	buf     map[string][]byte
	deleted map[string]bool
	exclude map[string]bool
	Boot    time.Duration // wall time from Open to ready
}

// Result is one command's outcome.
type Result struct {
	ExitCode  int
	Stdout    string
	Stderr    string
	TimedOut  bool
	Truncated bool
	Duration  time.Duration
}

// ExecOptions bound a command. Zero values take the defaults.
type ExecOptions struct {
	Cwd       string        // default /work
	Timeout   time.Duration // default 30s
	MaxOutput int           // bytes per stream kept; default 64 KiB
	Stdin     []byte
	Env       map[string]string
}

// FindWasm returns the first smolbox.wasm found: $DBOX_WASM, ./dist,
// ~/.cache/dbox.
func FindWasm() (string, error) {
	cands := []string{os.Getenv("DBOX_WASM"), "dist/smolbox.wasm"}
	if home, err := os.UserHomeDir(); err == nil {
		cands = append(cands, filepath.Join(home, ".cache", "dbox", "smolbox.wasm"))
	}
	for _, c := range cands {
		if c == "" {
			continue
		}
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c, nil
		}
	}
	return "", errors.New("smolbox.wasm not found: set DBOX_WASM, or put it in ./dist or ~/.cache/dbox (make wasm builds it)")
}

// Open boots the VM, mounts cfg.HostDir and copies it into /work.
func Open(ctx context.Context, cfg Config) (*Workspace, error) {
	start := time.Now()
	w := &Workspace{buf: map[string][]byte{}, deleted: map[string]bool{}, exclude: map[string]bool{}}
	ex := cfg.Exclude
	if ex == nil {
		ex = DefaultExclude
	}
	for _, e := range ex {
		w.exclude[e] = true
	}
	if cfg.Wasm == "" {
		p, err := FindWasm()
		if err != nil {
			return nil, err
		}
		cfg.Wasm = p
	}
	var mounts []hostfs.Mount
	if cfg.HostDir != "" {
		abs, err := filepath.Abs(cfg.HostDir)
		if err == nil {
			abs, err = filepath.EvalSymlinks(abs)
		}
		if err != nil {
			return nil, fmt.Errorf("mount %s: %w", cfg.HostDir, err)
		}
		max := cfg.MaxBytes
		if max == 0 {
			max = 40 << 20
		}
		size, err := w.treeSize(abs)
		if err != nil {
			return nil, err
		}
		if size > max {
			return nil, fmt.Errorf("mount %s: %d MiB after excludes is over the %d MiB the VM's memory overlay can hold; mount a subfolder", abs, size>>20, max>>20)
		}
		w.host = abs
		mounts = append(mounts, hostfs.Mount{HostPath: abs, GuestPath: HostMount})
	}
	if cfg.CacheDir != "" {
		if err := os.MkdirAll(cfg.CacheDir, 0o755); err != nil {
			return nil, err
		}
	}
	s, err := vm.Boot(ctx, vm.Options{WasmPath: cfg.Wasm, Mounts: mounts, BootTimeout: cfg.BootTimeout, CacheDir: cfg.CacheDir})
	if err != nil {
		return nil, err
	}
	w.s = s
	setup := "mkdir -p " + WorkDir
	if w.host != "" {
		var exArgs []string
		for _, e := range ex {
			exArgs = append(exArgs, "--exclude="+shQuote(e))
		}
		// through a file, not a pipe: the emulated guest can deadlock on
		// tar c | tar x for some trees (seen 2026-12-02 on bench/fixtures/toolkit)
		setup += " && cd " + HostMount + " && tar cf /dev/shm/.dbox-init.tar " + strings.Join(exArgs, " ") + " . && tar xf /dev/shm/.dbox-init.tar -C " + WorkDir + " && rm -f /dev/shm/.dbox-init.tar"
	}
	setup += " && touch " + stampFile
	r, err := w.Exec(ctx, setup, ExecOptions{Cwd: "/", Timeout: 120 * time.Second})
	if err != nil {
		s.Close()
		return nil, err
	}
	if r.ExitCode != 0 {
		s.Close()
		return nil, fmt.Errorf("workspace setup failed (%d): %s", r.ExitCode, r.Stderr)
	}
	w.Boot = time.Since(start)
	return w, nil
}

func (w *Workspace) skip(name string) bool { return w.exclude[name] }

// ignored reports whether a path is generated noise that is never a change:
// inside an excluded directory, or a compiled file.
func (w *Workspace) ignored(c string) bool {
	parts := strings.Split(c, "/")
	for _, p := range parts[:len(parts)-1] {
		if w.exclude[p] {
			return true
		}
	}
	return strings.HasSuffix(c, ".pyc") || strings.HasSuffix(c, ".o")
}

func (w *Workspace) treeSize(root string) (int64, error) {
	var n int64
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && p != root && w.skip(d.Name()) {
			return filepath.SkipDir
		}
		if d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n, err
}

// Close shuts the VM down.
func (w *Workspace) Close() error {
	if w.s == nil {
		return nil
	}
	return w.s.Close()
}

// HostDir is the mounted folder ("" when none).
func (w *Workspace) HostDir() string { return w.host }

// Exec runs a shell command in the guest.
func (w *Workspace) Exec(ctx context.Context, cmd string, o ExecOptions) (Result, error) {
	if o.Cwd == "" {
		o.Cwd = WorkDir
	}
	if o.Timeout == 0 {
		o.Timeout = 30 * time.Second
	}
	if o.MaxOutput == 0 {
		o.MaxOutput = 64 << 10
	}
	resp, err := w.s.Exec(ctx, protocol.Request{
		Op: protocol.OpExec, Cmd: cmd, Cwd: o.Cwd, Env: o.Env, Stdin: o.Stdin,
		TimeoutMS: int(o.Timeout / time.Millisecond), MaxOutput: o.MaxOutput,
	})
	if err != nil {
		return Result{}, err
	}
	if resp.Error != "" {
		return Result{}, fmt.Errorf("guest: %s", resp.Error)
	}
	return Result{
		ExitCode: resp.ExitCode, Stdout: string(resp.Stdout), Stderr: string(resp.Stderr),
		TimedOut: resp.TimedOut, Truncated: resp.Truncated, Duration: time.Duration(resp.DurationMS) * time.Millisecond,
	}, nil
}

// clean turns a workspace-relative path into a canonical one, refusing
// anything that leaves the workspace.
func clean(rel string) (string, error) {
	rel = strings.TrimPrefix(rel, WorkDir+"/")
	rel = strings.TrimPrefix(rel, "./")
	c := path.Clean("/" + rel)[1:]
	if c == "" || c == "." || strings.HasPrefix(c, "../") {
		return "", fmt.Errorf("path %q is outside the workspace", rel)
	}
	return c, nil
}

// hostPath maps a canonical path to the host, refusing symlink escapes.
func (w *Workspace) hostPath(c string) (string, error) {
	if w.host == "" {
		return "", fs.ErrNotExist
	}
	p := filepath.Join(w.host, filepath.FromSlash(c))
	dir := filepath.Dir(p)
	for {
		if r, err := filepath.EvalSymlinks(dir); err == nil {
			if r != w.host && !strings.HasPrefix(r, w.host+string(filepath.Separator)) {
				return "", fmt.Errorf("path %q resolves outside the mounted folder", c)
			}
			break
		}
		if dir == w.host || dir == filepath.Dir(dir) {
			break
		}
		dir = filepath.Dir(dir)
	}
	if r, err := filepath.EvalSymlinks(p); err == nil && r != w.host && !strings.HasPrefix(r, w.host+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q resolves outside the mounted folder", c)
	}
	return p, nil
}

func (w *Workspace) readHost(c string) ([]byte, error) {
	p, err := w.hostPath(c)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(p)
}

// ReadFile returns a file's current content: the edit buffer if changed,
// otherwise the host file. It never touches the VM.
func (w *Workspace) ReadFile(rel string) ([]byte, error) {
	c, err := clean(rel)
	if err != nil {
		return nil, err
	}
	if w.deleted[c] {
		return nil, fs.ErrNotExist
	}
	if b, ok := w.buf[c]; ok {
		return b, nil
	}
	return w.readHost(c)
}

// maxPush is the most file bytes sent in one request: the frame is base64 of
// JSON holding base64, so 4 MiB frames carry a little over 2 MiB.
const maxPush = 1 << 20

// WriteFile records new content in the buffer and writes it into /work.
func (w *Workspace) WriteFile(ctx context.Context, rel string, data []byte) error {
	c, err := clean(rel)
	if err != nil {
		return err
	}
	gp := shQuote(WorkDir + "/" + c)
	first := true
	for off := 0; first || off < len(data); off += maxPush {
		end := min(off+maxPush, len(data))
		redir := ">>"
		cmd := "cat >> " + gp
		if first {
			redir = ">"
			cmd = "mkdir -p " + shQuote(path.Dir(WorkDir+"/"+c)) + " && cat " + redir + " " + gp
		}
		r, err := w.Exec(ctx, cmd, ExecOptions{Cwd: "/", Stdin: data[off:end]})
		if err != nil {
			return err
		}
		if r.ExitCode != 0 {
			return fmt.Errorf("write %s: %s", c, strings.TrimSpace(r.Stderr))
		}
		first = false
	}
	w.setBuf(c, data)
	return nil
}

func (w *Workspace) setBuf(c string, data []byte) {
	delete(w.deleted, c)
	if orig, err := w.readHost(c); err == nil && bytes.Equal(orig, data) {
		delete(w.buf, c) // back to the original: nothing to apply
		return
	}
	w.buf[c] = append([]byte(nil), data...)
}

// Sync pulls files that commands changed inside /work since the last sync
// into the buffer, and notes files they deleted. Files over maxPull are
// skipped and reported.
func (w *Workspace) Sync(ctx context.Context) (changed []string, err error) {
	const maxPull = 4 << 20
	r, err := w.Exec(ctx, "touch "+stampFile+".next && find . -type f -newer "+stampFile+" -size -"+fmt.Sprint(maxPull/1024)+"k", ExecOptions{Timeout: 60 * time.Second, MaxOutput: 1 << 20})
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(strings.TrimSpace(r.Stdout), "\n") {
		if line == "" {
			continue
		}
		c, err := clean(line)
		if err != nil || w.ignored(c) {
			continue
		}
		data, err := w.pull(ctx, c)
		if err != nil {
			return changed, err
		}
		if old, ok := w.buf[c]; ok && bytes.Equal(old, data) {
			continue
		}
		w.setBuf(c, data)
		changed = append(changed, c)
	}
	// deletions: host files that no longer exist in /work
	if w.host != "" {
		r, err := w.Exec(ctx, "find . -type f", ExecOptions{Timeout: 60 * time.Second, MaxOutput: 1 << 20})
		if err == nil && !r.Truncated {
			present := map[string]bool{}
			for _, l := range strings.Split(r.Stdout, "\n") {
				if c, err := clean(l); err == nil && !w.ignored(c) {
					present[c] = true
				}
			}
			for c := range w.buf {
				if !present[c] {
					delete(w.buf, c)
					if _, err := w.readHost(c); err == nil {
						w.deleted[c] = true
					}
				}
			}
			_ = filepath.WalkDir(w.host, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				if d.IsDir() && p != w.host && w.skip(d.Name()) {
					return filepath.SkipDir
				}
				if d.Type().IsRegular() {
					rel, _ := filepath.Rel(w.host, p)
					c := filepath.ToSlash(rel)
					if !present[c] && !w.deleted[c] {
						w.deleted[c] = true
						changed = append(changed, c)
					}
				}
				return nil
			})
		}
	}
	_, _ = w.Exec(ctx, "mv "+stampFile+".next "+stampFile, ExecOptions{Cwd: "/"})
	sort.Strings(changed)
	return changed, nil
}

// pull reads a guest file back over the console as base64.
func (w *Workspace) pull(ctx context.Context, c string) ([]byte, error) {
	r, err := w.Exec(ctx, "base64 "+shQuote(WorkDir+"/"+c), ExecOptions{Cwd: "/", MaxOutput: 8 << 20})
	if err != nil {
		return nil, err
	}
	if r.ExitCode != 0 || r.Truncated {
		return nil, fmt.Errorf("pull %s: exit %d truncated=%v %s", c, r.ExitCode, r.Truncated, r.Stderr)
	}
	return base64.StdEncoding.DecodeString(strings.Join(strings.Fields(r.Stdout), ""))
}

// Change is one pending edit against the host folder.
type Change struct {
	Path    string
	Old     []byte // nil: new file
	New     []byte // nil: deleted
	Deleted bool
}

// Changes lists pending edits, sorted by path.
func (w *Workspace) Changes() []Change {
	var out []Change
	for c, data := range w.buf {
		old, err := w.readHost(c)
		if err != nil {
			old = nil
		}
		out = append(out, Change{Path: c, Old: old, New: data})
	}
	for c := range w.deleted {
		old, _ := w.readHost(c)
		out = append(out, Change{Path: c, Old: old, Deleted: true})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// Diff is a unified diff of every pending change.
func (w *Workspace) Diff() string {
	var b strings.Builder
	for _, ch := range w.Changes() {
		b.WriteString(UnifiedDiff(ch.Path, string(ch.Old), string(ch.New), ch.Old == nil, ch.Deleted))
	}
	return b.String()
}

// Apply writes the named pending changes (all when paths is empty) to the
// host folder and clears them from the buffer.
func (w *Workspace) Apply(paths ...string) ([]string, error) {
	if w.host == "" {
		return nil, errors.New("nothing is mounted")
	}
	want := map[string]bool{}
	for _, p := range paths {
		c, err := clean(p)
		if err != nil {
			return nil, err
		}
		want[c] = true
	}
	var done []string
	for _, ch := range w.Changes() {
		if len(want) > 0 && !want[ch.Path] {
			continue
		}
		hp, err := w.hostPath(ch.Path)
		if err != nil {
			return done, err
		}
		if ch.Deleted {
			if err := os.Remove(hp); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return done, err
			}
			delete(w.deleted, ch.Path)
		} else {
			mode := fs.FileMode(0o644)
			if st, err := os.Stat(hp); err == nil {
				mode = st.Mode().Perm()
			}
			if err := os.MkdirAll(filepath.Dir(hp), 0o755); err != nil {
				return done, err
			}
			if err := os.WriteFile(hp, ch.New, mode); err != nil {
				return done, err
			}
			delete(w.buf, ch.Path)
		}
		done = append(done, ch.Path)
	}
	return done, nil
}

// Discard drops pending changes from the buffer (all when paths is empty)
// and restores those files in /work from the host.
func (w *Workspace) Discard(ctx context.Context, paths ...string) error {
	targets := paths
	if len(targets) == 0 {
		for _, ch := range w.Changes() {
			targets = append(targets, ch.Path)
		}
	}
	for _, p := range targets {
		c, err := clean(p)
		if err != nil {
			return err
		}
		delete(w.buf, c)
		delete(w.deleted, c)
		orig, err := w.readHost(c)
		if err != nil {
			_, _ = w.Exec(ctx, "rm -f "+shQuote(WorkDir+"/"+c), ExecOptions{Cwd: "/"})
			continue
		}
		if err := w.WriteFile(ctx, c, orig); err != nil {
			return err
		}
	}
	return nil
}

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// ShQuote quotes s for the guest shell.
func ShQuote(s string) string { return shQuote(s) }

// Snapshot is the edit buffer's state at a moment, for trying a command and
// undoing it (Restore).
type Snapshot struct {
	buf     map[string][]byte
	deleted map[string]bool
}

// Snapshot copies the edit buffer's state.
func (w *Workspace) Snapshot() Snapshot {
	s := Snapshot{buf: map[string][]byte{}, deleted: map[string]bool{}}
	for k, v := range w.buf {
		s.buf[k] = v
	}
	for k := range w.deleted {
		s.deleted[k] = true
	}
	return s
}

// content is a path's contents under a buffer state; ok=false when absent.
func (w *Workspace) content(buf map[string][]byte, deleted map[string]bool, c string) ([]byte, bool) {
	if deleted[c] {
		return nil, false
	}
	if b, ok := buf[c]; ok {
		return b, true
	}
	b, err := w.readHost(c)
	return b, err == nil
}

// ChangedSince lists paths whose contents differ from the snapshot (call
// Sync first so commands' changes are in the buffer).
func (w *Workspace) ChangedSince(s Snapshot) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range []map[string]bool{keysOf(w.buf), w.deleted, keysOf(s.buf), s.deleted} {
		for c := range m {
			if seen[c] {
				continue
			}
			seen[c] = true
			a, aok := w.content(s.buf, s.deleted, c)
			b, bok := w.content(w.buf, w.deleted, c)
			if aok != bok || !bytes.Equal(a, b) {
				out = append(out, c)
			}
		}
	}
	sort.Strings(out)
	return out
}

func keysOf(m map[string][]byte) map[string]bool {
	out := map[string]bool{}
	for k := range m {
		out[k] = true
	}
	return out
}

// Restore puts the guest's /work and the buffer back to a snapshot.
func (w *Workspace) Restore(ctx context.Context, s Snapshot) error {
	for _, c := range w.ChangedSince(s) {
		if data, ok := w.content(s.buf, s.deleted, c); ok {
			if err := w.WriteFile(ctx, c, data); err != nil {
				return err
			}
		} else if _, err := w.Exec(ctx, "rm -f "+shQuote(WorkDir+"/"+c), ExecOptions{Cwd: "/"}); err != nil {
			return err
		}
	}
	w.buf, w.deleted = map[string][]byte{}, map[string]bool{}
	for k, v := range s.buf {
		w.buf[k] = v
	}
	for k := range s.deleted {
		w.deleted[k] = true
	}
	return nil
}
