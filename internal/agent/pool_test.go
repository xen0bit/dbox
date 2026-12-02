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

func TestParseEdit(t *testing.T) {
	in := "<tool_call>\n<function=edit_file>\n<parameter=path>\ntasker/jobs.py\n</parameter>\n<parameter=old>\n    return [j for j in jobs if j.enabled and j.priority]\n</parameter>\n<parameter=new>\n    return [j for j in jobs if j.enabled]\n</parameter>\n</function>\n"
	e := parseEdit(in)
	if e == nil || e.Path != "tasker/jobs.py" || e.Old != "    return [j for j in jobs if j.enabled and j.priority]" || e.New != "    return [j for j in jobs if j.enabled]" {
		t.Fatalf("parseEdit: %+v", e)
	}
	if parseEdit("<function=run_command>\n<parameter=command>\nls\n</parameter>") != nil {
		t.Error("run_command parsed as edit")
	}
	if e2 := parseEdit(e.call); e2 == nil || *e2 != *e {
		t.Errorf("call does not round-trip: %+v", e2)
	}
}

func TestMatchLoose(t *testing.T) {
	cur := "a = 1  \nb = 2\nc = 3\n"
	if got := matchLoose(cur, "a = 1\nb = 2"); got != "a = 1  \nb = 2" {
		t.Errorf("matchLoose = %q", got)
	}
	if matchLoose("x\ny\nx\ny\n", "x\ny") != "" {
		t.Error("ambiguous match accepted")
	}
}

func TestShimTool(t *testing.T) {
	if got := shimTool("<function=read_file>\n<parameter=path>\nsrc/a.py\n</parameter>\n</function>"); got != "cat -n 'src/a.py'" {
		t.Errorf("read_file -> %q", got)
	}
	if got := shimTool("<function=grep>\n<parameter=pattern>\nTODO\n</parameter>\n</function>"); got != "rg -n 'TODO' '.'" {
		t.Errorf("grep -> %q", got)
	}
	if shimTool("<function=run_command>\n<parameter=command>\nls\n</parameter>") != "" {
		t.Error("run_command shimmed")
	}
}
