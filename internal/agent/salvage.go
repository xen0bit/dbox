package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/xen0bit/dbox/internal/llm"
)

// A tool call that runs past the reply's token limit arrives cut off: its
// arguments are unfinished JSON. Creating a file is the usual case (the
// LLM writes a whole program in one call). The complete lines it got
// through are written, and the LLM is told where the file stops, so the
// next step continues it with edit; nothing is thrown away.

func cutOffNote(budget int, what string) string {
	if what == "" {
		what = "Nothing was done."
	}
	return fmt.Sprintf("error: this call was cut off: a reply holds about %d tokens and the call ran past that. %s "+
		"Write a long file in parts: create it with write and the first part, then add each further part with edit, oldString the file's last few lines and newString those lines followed by the next part. Keep each part well under the limit.", budget, what)
}

// salvage handles a call whose arguments are not valid JSON. It returns
// the tool output to show the LLM and arguments (valid JSON) to keep in
// the history in place of the broken ones.
func (a *Agent) salvage(ctx context.Context, rt recTools, c llm.ToolCall, budget int, cut bool) (out, args string) {
	m := partialArgs(c.Args)
	if !cut {
		return "error: arguments are not valid JSON", keepArgs(m, "")
	}
	path, nw := m["filePath"], m["content"]
	if c.Name == "write" && path != "" {
		if i := strings.LastIndexByte(nw, '\n'); i >= 0 {
			nw = nw[:i+1] // whole lines only
		} else {
			nw = ""
		}
		if nw != "" {
			res := rt.Write(ctx, path, nw)
			if res.Code == 0 {
				a.emit("note", fmt.Sprintf("the LLM's write ran past the reply limit; kept the first %d lines of %s and asked it to continue", strings.Count(nw, "\n"), path), 0)
				ls := strings.Split(strings.TrimRight(nw, "\n"), "\n")
				tail := ls[max(len(ls)-3, 0):]
				return cutOffNote(budget, fmt.Sprintf("The first %d lines of %s were written. It now ends with:\n%s\nContinue the file from there with edit, oldString set to those last lines and newString set to them followed by the next part.",
					len(ls), path, strings.Join(tail, "\n"))), keepArgs(map[string]string{"filePath": path, "content": nw}, "")
			}
		}
	}
	a.emit("note", "the LLM's tool call ran past the reply limit and was cut off; asking it to write in parts", 0)
	return cutOffNote(budget, ""), keepArgs(m, "(cut off)")
}

// keepArgs is valid JSON for the history: the arguments that were read,
// with the long text field (content, newString) replaced by note when given.
func keepArgs(m map[string]string, note string) string {
	k := map[string]string{}
	for key, v := range m {
		k[key] = v
	}
	if note != "" {
		for _, f := range []string{"content", "newString"} {
			if _, ok := k[f]; ok {
				k[f] = note
			}
		}
	}
	b, _ := json.Marshal(k)
	return string(b)
}

var partialEscape = regexp.MustCompile(`\\u[0-9a-fA-F]{0,3}$`)

// PartialArgs reads the string fields of a tool call's arguments while they
// are still arriving (or were cut off).
func PartialArgs(s string) map[string]string { return partialArgs(s) }

// partialArgs reads the string fields of unfinished JSON arguments.
func partialArgs(s string) map[string]string {
	s = strings.TrimSpace(s)
	s = partialEscape.ReplaceAllString(s, "")
	if n := len(s) - len(strings.TrimRight(s, `\`)); n%2 == 1 {
		s = s[:len(s)-1] // a dangling escape
	}
	for _, end := range []string{"", `"}`, `}`, `""}`, `:""}`} {
		var raw map[string]any
		if json.Unmarshal([]byte(s+end), &raw) == nil {
			out := map[string]string{}
			for k, v := range raw {
				if str, ok := v.(string); ok {
					out[k] = str
				}
			}
			return out
		}
	}
	return map[string]string{}
}
