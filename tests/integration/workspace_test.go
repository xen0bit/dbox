//go:build integration

package integration

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xen0bit/dbox/internal/sandbox"
)

func wasm(t *testing.T) string {
	t.Helper()
	p := filepath.Join("..", "..", "dist", "smolbox.wasm")
	if _, err := os.Stat(p); err != nil {
		t.Skip("dist/smolbox.wasm missing")
	}
	return p
}

func TestWorkspaceRoundTrip(t *testing.T) {
	host := t.TempDir()
	os.WriteFile(filepath.Join(host, "a.txt"), []byte("one\ntwo\n"), 0o644)
	os.MkdirAll(filepath.Join(host, "src"), 0o755)
	os.WriteFile(filepath.Join(host, "src", "b.py"), []byte("x = 1\n"), 0o644)
	os.WriteFile(filepath.Join(host, "gone.txt"), []byte("bye\n"), 0o644)
	os.MkdirAll(filepath.Join(host, ".git"), 0o755)
	os.WriteFile(filepath.Join(host, ".git", "HEAD"), []byte("ref\n"), 0o644)

	ctx := context.Background()
	cache := filepath.Join(os.TempDir(), "dbox-test-wazero-cache")
	start := time.Now()
	w, err := sandbox.Open(ctx, sandbox.Config{Wasm: wasm(t), HostDir: host, CacheDir: cache})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	t.Logf("boot %v (Open measured %v)", time.Since(start), w.Boot)

	r, err := w.Exec(ctx, "find . -type f | sort", sandbox.ExecOptions{})
	if err != nil || r.ExitCode != 0 {
		t.Fatal(err, r)
	}
	if strings.Contains(r.Stdout, ".git") || !strings.Contains(r.Stdout, "./src/b.py") {
		t.Fatalf("work tree: %q", r.Stdout)
	}

	// agent edit through the buffer
	if err := w.WriteFile(ctx, "src/b.py", []byte("x = 2\n")); err != nil {
		t.Fatal(err)
	}
	r, _ = w.Exec(ctx, "cat src/b.py", sandbox.ExecOptions{})
	if r.Stdout != "x = 2\n" {
		t.Fatalf("guest sees %q", r.Stdout)
	}
	// command edits + new file + delete, pulled by Sync
	time.Sleep(1100 * time.Millisecond) // -newer has 1s granularity on some fs
	r, _ = w.Exec(ctx, "sed -i 's/two/TWO/' a.txt && echo new > n.txt && rm gone.txt", sandbox.ExecOptions{})
	if r.ExitCode != 0 {
		t.Fatal(r.Stderr)
	}
	changed, err := w.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("synced %v", changed)
	d := w.Diff()
	for _, want := range []string{"+TWO", "+x = 2", "+++ b/n.txt", "--- a/gone.txt", "+++ /dev/null"} {
		if !strings.Contains(d, want) {
			t.Fatalf("diff lacks %q:\n%s", want, d)
		}
	}
	// host untouched until Apply
	if b, _ := os.ReadFile(filepath.Join(host, "a.txt")); string(b) != "one\ntwo\n" {
		t.Fatal("host changed before apply")
	}
	done, err := w.Apply()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("applied %v", done)
	if b, _ := os.ReadFile(filepath.Join(host, "a.txt")); string(b) != "one\nTWO\n" {
		t.Fatalf("host a.txt = %q", b)
	}
	if _, err := os.Stat(filepath.Join(host, "gone.txt")); !os.IsNotExist(err) {
		t.Fatal("gone.txt still on host")
	}
	if len(w.Changes()) != 0 {
		t.Fatalf("changes left: %v", w.Changes())
	}
}
