package agent

import "testing"

func TestParseMoveKeepsMultiline(t *testing.T) {
	cmd := "python3 - <<'EOF'\nprint(1)\nEOF"
	for _, in := range []string{
		"<tool_call>\n<function=run_command>\n<parameter=command>\n" + cmd + "\n</parameter>\n</function>\n</tool_call>",
		"RUN: " + cmd,
	} {
		kind, body := parseMove(in)
		if kind != "run" || body != cmd {
			t.Errorf("parseMove(%q) = %q, %q", in, kind, body)
		}
	}
	if k := trimKey(string(make([]byte, 1000))); len(k) > 400 {
		t.Errorf("trimKey too long: %d", len(k))
	}
	used := map[string]int{"a": 1}
	if uniqueKey("a", used) == "a" {
		t.Error("uniqueKey reused a key")
	}
}
