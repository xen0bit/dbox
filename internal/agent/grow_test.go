package agent

import "testing"

func TestInduce(t *testing.T) {
	src := map[string]string{
		"task":          "Which host does deploy.sh deploy to?",
		"latest_output": "bin/deploy.sh\nbin/backup.sh\n",
	}
	order := []string{"task", "latest_output", "outputs"}
	cases := []struct{ text, want string }{
		{"rg -n 'host' bin/deploy.sh", "rg -n '{host}' {bin/deploy.sh}"},
		{"grep -c TODO src | head -20", "grep -c TODO src | head -20"},
		{"cat bin/deploy.sh", "cat {bin/deploy.sh}"},
	}
	for _, c := range cases {
		spans := induce(c.text, src, order)
		got, prev := "", 0
		for _, s := range spans {
			got += c.text[prev:s.lo] + "{" + s.value + "}"
			prev = s.hi
		}
		got += c.text[prev:]
		if got != c.want {
			t.Errorf("%q: got %q want %q", c.text, got, c.want)
		}
	}
}

func TestAntiUnify(t *testing.T) {
	cases := []struct{ tmpl, text, want string }{
		{"cat bin/backup.sh", "cat bin/deploy.sh", "cat {h1}"},
		{"cat {h1}", "cat config/app.ini", ""}, // nothing new differs
		{"rg -n '{h1}' bin/deploy.sh", "rg -n 'port' config/app.ini", "rg -n '{h1}' {h2}"},
		{"head -50 CHANGELOG.md", "tail -5 CHANGELOG.md", ""}, // structure differs
		{"cat a.txt", "cat a.txt b.txt", ""},
	}
	for _, c := range cases {
		got, _ := antiUnify(c.tmpl, c.text)
		if got != c.want {
			t.Errorf("antiUnify(%q,%q)=%q want %q", c.tmpl, c.text, got, c.want)
		}
	}
	v, ok := holeValues("rg -n '{h1}' {h2}", "rg -n 'port' config/app.ini")
	if !ok || v["h1"] != "port" || v["h2"] != "config/app.ini" {
		t.Errorf("holeValues: %v %v", v, ok)
	}
}
