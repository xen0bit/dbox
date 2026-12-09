package agent

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/xen0bit/dbox/internal/llm"
)

// A small LLM sometimes starts a long call as prose ("Let me create the
// file: ```bash cat > f << 'EOF' ...") and finishes it in its tool-call
// markup (</parameter><parameter=description>...</function></tool_call>)
// without ever opening it. The server cannot parse that, so the reply
// would end the turn as text. recoverCall rebuilds the call: the unopened
// first argument is the fenced block it began in, the others are in the
// markup, and the tool follows from the arguments' names.

var (
	paramRe = regexp.MustCompile(`(?s)<parameter=(\w+)>\n?(.*?)\n?</parameter>`)
	funcRe  = regexp.MustCompile(`<function=(\w+)>`)
	fenceRe = regexp.MustCompile("```(?:bash|sh|shell)?\n")
)

func recoverCall(text string) (llm.ToolCall, bool) {
	if !strings.Contains(text, "</parameter>") || !(strings.Contains(text, "</tool_call>") || strings.Contains(text, "</function>")) {
		return llm.ToolCall{}, false
	}
	args := map[string]any{}
	firstClose := strings.Index(text, "</parameter>")
	firstOpen := strings.Index(text, "<parameter=")
	if firstOpen < 0 || firstClose < firstOpen {
		// the first argument was never opened: it is the fenced block
		head := text[:firstClose]
		locs := fenceRe.FindAllStringIndex(head, -1)
		if len(locs) == 0 {
			return llm.ToolCall{}, false
		}
		args["command"] = strings.TrimRight(head[locs[len(locs)-1][1]:], "\n")
	}
	for _, m := range paramRe.FindAllStringSubmatch(text, -1) {
		if _, ok := args[m[1]]; !ok {
			args[m[1]] = m[2]
		}
	}
	name := ""
	if m := funcRe.FindStringSubmatch(text); m != nil {
		name = m[1]
	}
	has := func(k string) bool { v, _ := args[k].(string); return v != "" }
	if name == "" {
		switch {
		case has("command"):
			name = "bash"
		case has("filePath") && has("oldString"):
			name = "edit"
		case has("filePath") && has("content"):
			name = "write"
		case has("filePath"):
			name = "read"
		}
	}
	ok := map[string]bool{"bash": has("command"), "read": has("filePath"), "write": has("filePath"), "edit": has("filePath") && has("oldString")}[name]
	if !ok {
		return llm.ToolCall{}, false
	}
	b, _ := json.Marshal(args)
	return llm.ToolCall{Name: name, Args: string(b)}, true
}
