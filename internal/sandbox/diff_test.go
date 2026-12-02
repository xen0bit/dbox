package sandbox

import "testing"

func TestUnifiedDiff(t *testing.T) {
	old := "a\nb\nc\nd\ne\nf\ng\nh\ni\nj\n"
	new := "a\nb\nc\nD\ne\nf\ng\nh\ni\nj\nk\n"
	got := UnifiedDiff("x.txt", old, new, false, false)
	want := "--- a/x.txt\n+++ b/x.txt\n@@ -1,10 +1,11 @@\n a\n b\n c\n-d\n+D\n e\n f\n g\n h\n i\n j\n+k\n"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	if d := UnifiedDiff("n.txt", "", "hi\n", true, false); d != "--- /dev/null\n+++ b/n.txt\n@@ -0,0 +1 @@\n+hi\n" {
		t.Fatalf("create: %q", d)
	}
	if d := UnifiedDiff("n.txt", "x", "y", false, false); d != "--- a/n.txt\n+++ b/n.txt\n@@ -1 +1 @@\n-x\n\\ No newline at end of file\n+y\n\\ No newline at end of file\n" {
		t.Fatalf("nonl: %q", d)
	}
	long := ""
	for i := 0; i < 30; i++ {
		long += "l\n"
	}
	if d := UnifiedDiff("s.txt", "x\n"+long+"y\n", "X\n"+long+"Y\n", false, false); d != "--- a/s.txt\n+++ b/s.txt\n@@ -1,4 +1,4 @@\n-x\n+X\n l\n l\n l\n@@ -29,4 +29,4 @@\n l\n l\n l\n-y\n+Y\n" {
		t.Fatalf("two hunks: %q", d)
	}
}

func TestClean(t *testing.T) {
	for in, want := range map[string]string{"a/b.go": "a/b.go", "/work/a.go": "a.go", "./x": "x", "a/../b": "b"} {
		if got, err := clean(in); err != nil || got != want {
			t.Errorf("clean(%q) = %q, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", ".", "../x", "/work/../etc/passwd"} {
		if c, err := clean(bad); err == nil && (c == "" || c[0] == '.') {
			t.Errorf("clean(%q) accepted: %q", bad, c)
		}
	}
}
