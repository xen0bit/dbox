// Package cache is dbox's tool-call cache: a SQLite library of the tool
// calls seen before, generalized into templates (shapes with typed holes),
// grouped into families and categories, and linked by how often one
// follows another. d1 picks from it the next calls to offer the LLM.
package cache

import (
	"path"
	"regexp"
	"strings"
)

// A shape is a call with its literals replaced by typed holes, written
// ⟨type⟩: ⟨path⟩, ⟨arg⟩ (a bare word), ⟨str⟩ (a quoted string or a
// substitution), ⟨num⟩, ⟨url⟩, ⟨hash⟩, ⟨script⟩ (a heredoc body). What
// stays literal is the command's form: programs, subcommands, flags,
// operators. The brackets never occur in commands.
const (
	holeOpen  = "⟨"
	holeClose = "⟩"
)

// Call is one tool call made generic.
type Call struct {
	Tool   string   // bash, read, edit, write
	Shape  string   // the call with holes
	Family string   // the program and subcommand (git diff), or the tool and file kind (read .go)
	Values []string // the holes' values, in order
	Desc   string   // bash: the call's description
}

// Holes lists a shape's hole types in order.
func Holes(shape string) []string {
	var out []string
	for _, m := range holeRe.FindAllStringSubmatch(shape, -1) {
		out = append(out, m[1])
	}
	return out
}

var holeRe = regexp.MustCompile(`⟨(\w+)⟩`)

// Fill puts values into a shape's holes; missing values leave the hole.
func Fill(shape string, values []string) string {
	i := 0
	return holeRe.ReplaceAllStringFunc(shape, func(h string) string {
		if i < len(values) {
			i++
			return values[i-1]
		}
		return h
	})
}

// Generalize makes a call generic. dir is the session's project directory
// (absolute paths under it become relative).
func Generalize(tool string, args map[string]any, dir string) (Call, bool) {
	s := func(k ...string) string {
		for _, key := range k {
			if v, ok := args[key].(string); ok {
				return v
			}
		}
		return ""
	}
	switch tool {
	case "bash", "shell":
		cmd := strings.TrimSpace(s("command"))
		if cmd == "" {
			return Call{}, false
		}
		c := bashCall(relCmd(cmd, dir))
		c.Desc = s("description")
		return c, true
	case "read", "edit", "write":
		p := relPath(s("filePath", "path"), dir)
		if p == "" {
			return Call{}, false
		}
		c := Call{Tool: tool, Shape: holeOpen + "path" + holeClose, Family: tool + " " + kind(p), Values: []string{p}}
		return c, true
	case "grep":
		// opencode's grep tool, as the bash call that does the same
		cmd := "rg -n " + shQuote(s("pattern"))
		if inc := s("include"); inc != "" {
			cmd += " --glob " + shQuote(inc)
		}
		if p := relPath(s("path"), dir); p != "" && p != "." {
			cmd += " " + shQuote(p)
		}
		return bashCall(cmd), true
	case "glob":
		cmd := "rg --files -g " + shQuote(s("pattern"))
		if p := relPath(s("path"), dir); p != "" && p != "." {
			cmd += " " + shQuote(p)
		}
		return bashCall(cmd), true
	}
	return Call{}, false
}

// kind is a file's kind for families: its extension, or its name when it
// has none (Makefile, Dockerfile), or "dir".
func kind(p string) string {
	if strings.HasSuffix(p, "/") || p == "." {
		return "dir"
	}
	b := path.Base(p)
	if e := path.Ext(b); e != "" && e != b {
		return strings.ToLower(e)
	}
	if strings.Contains(b, ".") {
		return b
	}
	return b
}

func relPath(p, dir string) string {
	p = strings.TrimSpace(p)
	for _, root := range []string{strings.TrimRight(dir, "/"), "/work"} {
		if root == "" || root == "/" {
			continue
		}
		if p == root {
			return "."
		}
		if strings.HasPrefix(p, root+"/") {
			return strings.TrimPrefix(p, root+"/")
		}
	}
	return strings.TrimPrefix(p, "./")
}

// relCmd makes the project directory implicit in a command: paths under it
// become relative, and a leading cd into it is dropped.
func relCmd(cmd, dir string) string {
	for _, root := range []string{strings.TrimRight(dir, "/"), "/work"} {
		if root == "" || root == "/" {
			continue
		}
		cmd = strings.ReplaceAll(cmd, root+"/", "")
		cmd = regexp.MustCompile(`(^|[\s=:'"])`+regexp.QuoteMeta(root)+`($|[\s'";|&)])`).ReplaceAllString(cmd, "${1}.${2}")
	}
	return cdPrefix.ReplaceAllString(cmd, "")
}

var cdPrefix = regexp.MustCompile(`^cd\s+(\.|"\.?"|'\.?')\s*(&&|;)\s*`)

// subcommanded programs: their first bare word belongs to the family
var subcommanded = map[string]bool{
	"git": true, "go": true, "npm": true, "npx": true, "yarn": true, "pnpm": true, "bun": true, "cargo": true,
	"docker": true, "kubectl": true, "gh": true, "pip": true, "pip3": true, "uv": true, "make": true,
	"systemctl": true, "apt": true, "apt-get": true, "brew": true, "dotnet": true, "mvn": true, "gradle": true,
	"poetry": true, "conda": true, "terraform": true, "helm": true, "rustup": true, "deno": true, "journalctl": false,
	"secstate": true, "opencode": true, "claude": true, "bazel": true, "ninja": true, "cmake": true,
}

// simpleRe is a quoted value that is one word, a path or a glob
var simpleRe = regexp.MustCompile(`^[\w./*?~@:+,=%-]+$`)

// wrapper programs run the program named after them
var wrapper = map[string]bool{"xargs": true, "sudo": true, "time": true, "env": true, "nohup": true, "exec": true, "command": true, "nice": true}

var (
	numRe   = regexp.MustCompile(`^-?\d+(\.\d+)?[kKmMgG]?$`)
	hashRe  = regexp.MustCompile(`^[0-9a-f]{7,64}$`)
	urlRe   = regexp.MustCompile(`^[a-z][a-z0-9+.-]*://`)
	assign  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
	extRe   = regexp.MustCompile(`\.[A-Za-z0-9]{1,6}$`)
	wordRe  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.:+-]*$`)
	globChr = "*?["
)

// bashCall generalizes a command.
func bashCall(cmd string) Call {
	c := Call{Tool: "bash"}
	var shape strings.Builder
	segStart := true // the next word starts a command
	segFamily := ""  // this command's program (and subcommand)
	prev := ""
	for _, tk := range lex(cmd) {
		if tk.sep != "" {
			shape.WriteString(tk.sep)
			if tk.cmdSep {
				segStart, segFamily = true, ""
			}
			continue
		}
		w := tk.word
		if tk.script {
			shape.WriteString(hole(&c, "script", w))
			continue
		}
		if segStart {
			if assign.MatchString(w) && !tk.quoted {
				// VAR=value before the program
				i := strings.IndexByte(w, '=')
				shape.WriteString(w[:i+1] + classify(&c, w[i+1:], false))
				continue
			}
			segStart = false
			prog := w
			if strings.Contains(w, "/") && !tk.quoted {
				prog = path.Base(w)
				shape.WriteString(hole(&c, "path", w))
			} else {
				shape.WriteString(w)
			}
			if c.Family == "" && prog != "cd" {
				c.Family = prog
			}
			segFamily, prev = prog, prog
			if prog == "cd" {
				segFamily = ""
			}
			continue
		}
		if wrapper[prev] && !tk.quoted && wordRe.MatchString(w) {
			// xargs grep, sudo apt, timeout 5 curl: the wrapped program
			prev = w
			shape.WriteString(w)
			continue
		}
		if segFamily != "" && !tk.quoted && wordRe.MatchString(w) && !strings.HasPrefix(w, "-") && subcommanded[segFamily] {
			if c.Family == segFamily {
				c.Family += " " + w
			}
			segFamily += " " + w
			prev = w
			shape.WriteString(w)
			continue
		}
		if (segFamily == "python" || segFamily == "python3") && w == "-m" {
			segFamily += " -m"
			if !strings.Contains(c.Family, " ") {
				c.Family += " -m"
			}
			shape.WriteString(w)
			continue
		} else if strings.HasSuffix(segFamily, " -m") && !tk.quoted {
			segFamily += " " + w
			if strings.HasSuffix(c.Family, " -m") {
				c.Family += " " + w
			}
			shape.WriteString(w)
			continue
		}
		prev = w
		shape.WriteString(classify(&c, w, tk.quoted))
	}
	c.Shape = strings.TrimSpace(shape.String())
	if c.Family == "" {
		c.Family = "bash"
	}
	return c
}

func hole(c *Call, typ, value string) string {
	c.Values = append(c.Values, value)
	return holeOpen + typ + holeClose
}

// classify keeps a word that belongs to the command's form (flags,
// subcommands, operators' words) and makes a hole of a value.
func classify(c *Call, w string, quoted bool) string {
	switch {
	case w == "":
		return w
	case quoted:
		// a quoted word is typed by what it holds: "foo" and foo are the
		// same argument; a string with spaces or substitutions is a ⟨str⟩
		in, whole := unquote(w)
		if !whole || !simpleRe.MatchString(in) {
			return hole(c, "str", w)
		}
		typ := holeType(in)
		return hole(c, typ, w)
	case strings.Contains(w, "$(") || strings.Contains(w, "`"):
		return hole(c, "str", w)
	case strings.HasPrefix(w, "-"):
		if i := strings.IndexByte(w, '='); i > 0 {
			return w[:i+1] + classify(c, w[i+1:], false)
		}
		if numRe.MatchString(w[1:]) {
			return "-" + hole(c, "num", w[1:])
		}
		return w
	case urlRe.MatchString(w):
		return hole(c, "url", w)
	case numRe.MatchString(w):
		return hole(c, "num", w)
	case hashRe.MatchString(w) && strings.ContainsAny(w, "0123456789"):
		return hole(c, "hash", w)
	case strings.ContainsAny(w, "/~") || strings.ContainsAny(w, globChr) || extRe.MatchString(w) || w == "." || w == "..":
		return hole(c, "path", w)
	}
	return hole(c, "arg", w)
}

// holeType is the type of an unquoted value.
func holeType(w string) string {
	var c Call
	h := classify(&c, w, false)
	if m := holeRe.FindStringSubmatch(h); m != nil && h == m[0] {
		return m[1]
	}
	return "arg"
}

// unquote strips one level of quotes from a word that is wholly one quoted
// string.
func unquote(w string) (string, bool) {
	if len(w) >= 2 && (w[0] == '\'' || w[0] == '"') && w[len(w)-1] == w[0] {
		in := w[1 : len(w)-1]
		if !strings.ContainsRune(in, rune(w[0])) {
			return in, true
		}
	}
	return w, false
}

// token is a word or a separator of a command line.
type token struct {
	word   string
	quoted bool   // the word is (or contains) a quoted string
	script bool   // a heredoc body
	sep    string // whitespace or an operator, kept as written
	cmdSep bool   // the separator starts a new command (| && || ; newline)
}

// lex splits a command line into words and separators, respecting quotes,
// $( ), backticks and heredocs.
func lex(s string) []token {
	var out []token
	var heredocs []string // pending heredoc terminators
	i := 0
	for i < len(s) {
		ch := s[i]
		switch {
		case ch == '\n' && len(heredocs) > 0:
			// the bodies follow this line
			out = append(out, token{sep: "\n", cmdSep: true})
			i++
			for _, term := range heredocs {
				end := i
				found := false
				for end <= len(s) {
					nl := strings.IndexByte(s[end:], '\n')
					line := s[end:]
					if nl >= 0 {
						line = s[end : end+nl]
					}
					if strings.TrimSpace(line) == term {
						body := s[i:end]
						out = append(out, token{word: body, script: true}, token{sep: line})
						if nl >= 0 {
							i = end + nl
						} else {
							i = len(s)
						}
						found = true
						break
					}
					if nl < 0 {
						break
					}
					end += nl + 1
				}
				if !found {
					out = append(out, token{word: s[i:], script: true})
					i = len(s)
				}
			}
			heredocs = nil
		case ch == ' ' || ch == '\t' || ch == '\n' || ch == '\\' && i+1 < len(s) && s[i+1] == '\n':
			j := i
			for j < len(s) && (s[j] == ' ' || s[j] == '\t' || s[j] == '\n' || s[j] == '\\' && j+1 < len(s) && s[j+1] == '\n') {
				if s[j] == '\\' {
					j++
				}
				j++
			}
			sep := s[i:j]
			nl := strings.Contains(strings.ReplaceAll(sep, "\\\n", ""), "\n")
			out = append(out, token{sep: sep, cmdSep: nl})
			i = j
		case strings.HasPrefix(s[i:], "&&") || strings.HasPrefix(s[i:], "||"):
			out = append(out, token{sep: s[i : i+2], cmdSep: true})
			i += 2
		case ch == '|' || ch == ';' || ch == '&' || ch == '(' || ch == ')':
			out = append(out, token{sep: string(ch), cmdSep: ch != ')'})
			i++
		case strings.HasPrefix(s[i:], "<<"):
			j := i + 2
			if j < len(s) && s[j] == '-' {
				j++
			}
			for j < len(s) && s[j] == ' ' {
				j++
			}
			k := j
			for k < len(s) && s[k] != ' ' && s[k] != '\n' && s[k] != ';' && s[k] != '|' && s[k] != '&' && s[k] != ')' {
				k++
			}
			term := strings.Trim(s[j:k], `'"`)
			if term != "" && !strings.HasPrefix(s[i:], "<<<") {
				heredocs = append(heredocs, term)
			}
			out = append(out, token{sep: s[i:k]})
			i = k
		case ch == '>' || ch == '<':
			j := i
			for j < len(s) && (s[j] == '>' || s[j] == '<' || s[j] == '&') {
				j++
			}
			if s[j-1] == '&' {
				// >&2, 2>&1, >&-
				for j < len(s) && (s[j] >= '0' && s[j] <= '9' || s[j] == '-') {
					j++
				}
			}
			out = append(out, token{sep: s[i:j]})
			i = j
		default:
			j, quoted := wordEnd(s, i)
			out = append(out, token{word: s[i:j], quoted: quoted})
			i = j
		}
	}
	// a fd number before a redirection is part of it (2>&1)
	for k := 0; k+1 < len(out); k++ {
		if out[k].word != "" && !out[k].quoted && numRe.MatchString(out[k].word) && len(out[k].word) == 1 && strings.HasPrefix(out[k+1].sep, ">") {
			out[k+1].sep = out[k].word + out[k+1].sep
			out = append(out[:k], out[k+1:]...)
		}
	}
	return out
}

// wordEnd finds the end of the word at i, and whether it has quotes.
func wordEnd(s string, i int) (int, bool) {
	quoted := false
	depth := 0
	for i < len(s) {
		ch := s[i]
		switch {
		case ch == '\\' && i+1 < len(s):
			i += 2
			continue
		case ch == '\'':
			quoted = true
			if k := strings.IndexByte(s[i+1:], '\''); k >= 0 {
				i += k + 2
			} else {
				return len(s), true
			}
			continue
		case ch == '"':
			quoted = true
			i++
			for i < len(s) && s[i] != '"' {
				if s[i] == '\\' {
					i++
				}
				i++
			}
			i++
			continue
		case ch == '`':
			quoted = true
			if k := strings.IndexByte(s[i+1:], '`'); k >= 0 {
				i += k + 2
			} else {
				return len(s), true
			}
			continue
		case ch == '$' && i+1 < len(s) && s[i+1] == '(':
			quoted = true
			depth++
			i += 2
			continue
		case ch == '(' && depth > 0:
			depth++
		case ch == ')' && depth > 0:
			depth--
			i++
			continue
		case depth == 0 && (ch == ' ' || ch == '\t' || ch == '\n' || ch == '|' || ch == ';' || ch == '&' || ch == '>' || ch == '<' || ch == '(' || ch == ')'):
			return min(i, len(s)), quoted
		}
		i++
	}
	return min(i, len(s)), quoted
}

func shQuote(s string) string {
	if s != "" && regexp.MustCompile(`^[A-Za-z0-9_./*-]+$`).MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
