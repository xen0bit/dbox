package tools

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// Edit matching, ported from opencode (packages/core/src/tool/plugin/edit.ts):
// oldString is matched against the LF view of the file that read shows,
// first exactly, then ignoring typographic quote, dash and space variants,
// then ignoring trailing whitespace on each line. Matched regions keep the
// file's own line endings. Strings that differ only in \r change the line
// endings themselves, on the exact bytes.

const crlf = "\r\n"

type span struct{ start, end int }

// normRune maps typographic variants to their plain form, one rune to one.
func normRune(r rune) rune {
	switch r {
	case '‘', '’', '‚', '‛':
		return '\''
	case '“', '”', '„', '‟':
		return '"'
	case '‐', '‑', '‒', '–', '—', '―', '−':
		return '-'
	case ' ', ' ', ' ', '　':
		return ' '
	}
	if r >= ' ' && r <= ' ' {
		return ' '
	}
	return r
}

func normalize(s string) string { return strings.Map(normRune, s) }

func occurrences(content, search string) []span {
	var out []span
	if search == "" {
		return nil
	}
	for off := 0; ; {
		i := strings.Index(content[off:], search)
		if i < 0 {
			return out
		}
		out = append(out, span{off + i, off + i + len(search)})
		off += i + len(search)
	}
}

// unicodeOccurrences finds search in content after normalizing both, and
// returns byte spans of content.
func unicodeOccurrences(content, search string) []span {
	cr := []rune(content)
	sr := []rune(normalize(search))
	if len(sr) == 0 {
		return nil
	}
	norm := make([]rune, len(cr))
	byteAt := make([]int, len(cr)+1)
	b := 0
	for i, r := range cr {
		norm[i] = normRune(r)
		byteAt[i] = b
		b += len(string(r))
	}
	byteAt[len(cr)] = b
	var out []span
	for i := 0; i+len(sr) <= len(norm); {
		if runesEqual(norm[i:i+len(sr)], sr) {
			out = append(out, span{byteAt[i], byteAt[i+len(sr)]})
			i += len(sr)
			continue
		}
		i++
	}
	return out
}

func runesEqual(a, b []rune) bool {
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

type viewLine struct {
	start, end, contentEnd int
	text                   string
	newline                bool
}

// lineOccurrences matches search line by line, ignoring trailing
// whitespace and typographic variants on each line.
func lineOccurrences(content, search string) []span {
	trailingNewline := strings.HasSuffix(search, "\n")
	expected := strings.Split(search, "\n")
	if trailingNewline {
		expected = expected[:len(expected)-1]
	}
	if len(expected) == 0 {
		return nil
	}
	var lines []viewLine
	for off := 0; off < len(content); {
		nl := strings.IndexByte(content[off:], '\n')
		l := viewLine{start: off}
		if nl < 0 {
			l.text, l.end = content[off:], len(content)
		} else {
			l.text, l.end, l.newline = content[off:off+nl], off+nl+1, true
		}
		l.contentEnd = off + len(l.text) - boolInt(strings.HasSuffix(l.text, "\r"))
		lines = append(lines, l)
		off = l.end
	}
	key := func(s string) string { return normalize(strings.TrimRightFunc(s, unicode.IsSpace)) }
	var out []span
	for i := 0; i+len(expected) <= len(lines); i++ {
		ok := true
		for j, e := range expected {
			if key(lines[i+j].text) != key(e) {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		last := lines[i+len(expected)-1]
		if trailingNewline && !last.newline {
			continue
		}
		c := span{lines[i].start, last.contentEnd}
		if trailingNewline {
			c.end = last.end
		}
		overlap := false
		for _, m := range out {
			if m.end > c.start && m.start < c.end {
				overlap = true
				break
			}
		}
		if !overlap {
			out = append(out, c)
		}
	}
	return out
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// lineEnding is the dominant line ending of text, or fallback on a tie.
func lineEnding(text, fallback string) string {
	c := strings.Count(text, crlf)
	lf := strings.Count(text, "\n") - c
	if c == lf {
		return fallback
	}
	if c > lf {
		return crlf
	}
	return "\n"
}

// EditText applies the edit to source. It returns the new text and the
// number of matches; msg is set when the edit cannot apply (with n == 0,
// it is the hint that follows "Could not find oldString").
func EditText(source, oldString, newString string, replaceAll bool) (out string, n int, msg string) {
	var matches []span
	var replace func(span) string
	endingsOnly := strings.ReplaceAll(oldString, "\r", "") == strings.ReplaceAll(newString, "\r", "")
	if endingsOnly {
		matches = occurrences(source, oldString)
		replace = func(span) string { return newString }
	} else {
		matches, replace = matchView(source, oldString, newString)
	}
	n = len(matches)
	if n == 0 {
		if h := missHint(source, oldString, newString); h != "" {
			return "", 0, "\n\n" + h
		}
		return "", 0, " "
	}
	if n > 1 && !replaceAll {
		return "", n, fmt.Sprintf("Found %d matches for oldString, but expected exactly one. Add more surrounding context to make oldString unique, or set replaceAll to true to replace every occurrence.", n)
	}
	sel := matches
	if !replaceAll {
		sel = matches[:1]
	}
	var b strings.Builder
	prev := 0
	for _, m := range sel {
		b.WriteString(source[prev:m.start])
		b.WriteString(replace(m))
		prev = m.end
	}
	b.WriteString(source[prev:])
	out = b.String()
	if out == source {
		if endingsOnly {
			return "", n, "No changes to apply: {path} already has those line endings."
		}
		return "", n, "No changes to apply: the edit leaves {path} unchanged. Line endings follow the file; to change them, write \\r explicitly in oldString or newString."
	}
	return out, n, ""
}

// matchView matches against the LF view and maps offsets back to source.
func matchView(source, oldString, newString string) ([]span, func(span) string) {
	view := strings.ReplaceAll(source, crlf, "\n")
	// positions (in the view) where a \r was removed
	var removed []int
	for i, k := 0, 0; ; k++ {
		j := strings.Index(source[i:], crlf)
		if j < 0 {
			break
		}
		removed = append(removed, i+j-k)
		i += j + 2
	}
	fileEnding := lineEnding(source, "\n")
	search := strings.ReplaceAll(oldString, crlf, "\n")
	replacement := strings.ReplaceAll(newString, crlf, "\n")
	ms := occurrences(view, search)
	if len(ms) == 0 {
		ms = unicodeOccurrences(view, search)
	}
	if len(ms) == 0 {
		ms = lineOccurrences(view, search)
	}
	before := func(off int) int {
		lo, hi := 0, len(removed)
		for lo < hi {
			mid := (lo + hi) / 2
			if removed[mid] < off {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		return lo
	}
	for i, m := range ms {
		ms[i] = span{m.start + before(m.start), m.end + before(m.end)}
	}
	return ms, func(m span) string {
		region := source[m.start:m.end]
		return withRegionEndings(region, replacement, lineEnding(region, fileEnding))
	}
}

// withRegionEndings joins the replacement's lines with endings taken from
// the matched region: a line that keeps a region line (longest common
// subsequence) reuses its ending, a line in a changed gap the ending of the
// line it replaces, any other the fallback.
func withRegionEndings(region, replacement, fallback string) string {
	before := regexp.MustCompile(`\r?\n`).Split(region, -1)
	endings := regexp.MustCompile(`\r?\n`).FindAllString(region, -1)
	after := strings.Split(replacement, "\n")
	key := func(s string) string { return normalize(strings.TrimRightFunc(s, unicode.IsSpace)) }
	bk := make([]string, len(before))
	for i, l := range before {
		bk[i] = key(l)
	}
	ak := make([]string, len(after))
	for i, l := range after {
		ak[i] = key(l)
	}
	src := alignLines(bk, ak)
	var b strings.Builder
	for i, l := range after {
		b.WriteString(l)
		if i == len(after)-1 {
			break
		}
		if s := src[i]; s >= 0 && s < len(endings) {
			b.WriteString(endings[s])
		} else {
			b.WriteString(fallback)
		}
	}
	return b.String()
}

// alignLines gives, for each line of after, the index of the before line it
// keeps or replaces, or -1.
func alignLines(before, after []string) []int {
	w := len(after) + 1
	tab := make([]int, (len(before)+1)*w)
	for i := len(before) - 1; i >= 0; i-- {
		for j := len(after) - 1; j >= 0; j-- {
			if before[i] == after[j] {
				tab[i*w+j] = tab[(i+1)*w+j+1] + 1
			} else {
				tab[i*w+j] = max(tab[(i+1)*w+j], tab[i*w+j+1])
			}
		}
	}
	res := make([]int, len(after))
	for i := range res {
		res[i] = -1
	}
	var gb, ga []int
	flush := func() {
		for k, j := range ga {
			if k < len(gb) {
				res[j] = gb[k]
			}
		}
		gb, ga = nil, nil
	}
	i, j := 0, 0
	for i < len(before) && j < len(after) {
		if before[i] == after[j] {
			flush()
			res[j] = i
			i++
			j++
			continue
		}
		if tab[(i+1)*w+j] >= tab[i*w+j+1] {
			gb = append(gb, i)
			i++
		} else {
			ga = append(ga, j)
			j++
		}
	}
	for ; i < len(before); i++ {
		gb = append(gb, i)
	}
	for ; j < len(after); j++ {
		ga = append(ga, j)
	}
	flush()
	return res
}

var (
	wsRun    = regexp.MustCompile(`\s+`)
	hasAlnum = regexp.MustCompile(`[\p{L}\p{N}]`)
)

// missHint helps the next attempt after a miss: newString is already there,
// or the lines closest to oldString, numbered like read output.
func missHint(source, oldString, newString string) string {
	view := strings.ReplaceAll(source, crlf, "\n")
	repl := strings.ReplaceAll(newString, crlf, "\n")
	if len(strings.TrimSpace(repl)) >= 20 && strings.Contains(normalize(view), normalize(repl)) {
		return "newString is already in the file, so this edit may already be applied."
	}
	key := func(l string) string { return strings.TrimSpace(wsRun.ReplaceAllString(normalize(l), " ")) }
	lines := strings.Split(view, "\n")
	search := strings.Split(strings.ReplaceAll(oldString, crlf, "\n"), "\n")
	pos := map[string][]int{}
	for i, l := range lines {
		k := key(l)
		if hasAlnum.MatchString(k) {
			pos[k] = append(pos[k], i)
		}
	}
	votes := map[int]int{}
	wanted := 0
	for off, l := range search {
		k := key(l)
		if !hasAlnum.MatchString(k) {
			continue
		}
		wanted++
		for _, i := range pos[k] {
			votes[i-off]++
		}
	}
	start, count := 0, 0
	for s, c := range votes {
		if c > count || (c == count && s < start) {
			start, count = s, c
		}
	}
	if count == 0 || count*2 < wanted {
		return ""
	}
	var matched []int
	for off, l := range search {
		k := key(l)
		i := start + off
		if k != "" && i >= 0 && i < len(lines) && key(lines[i]) == k {
			matched = append(matched, i)
		}
	}
	if len(matched) == 0 {
		return ""
	}
	from := matched[0]
	to := min(matched[len(matched)-1]+1, from+12)
	out := []string{"The closest lines in the file:"}
	for i := from; i < to; i++ {
		l := lines[i]
		if len(l) > 200 {
			l = l[:200] + "…"
		}
		out = append(out, fmt.Sprintf("%d: %s", i+1, l))
	}
	return strings.Join(out, "\n")
}
