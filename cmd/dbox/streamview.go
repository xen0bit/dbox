package main

import (
	"regexp"
	"strings"

	"github.com/charmbracelet/lipgloss"
)

// Parsing a partial completion for display, ported from smolbox
// (web/src/agent/parse.ts: splitThinking, previewBlocks). llama-server with
// --jinja normally hands reasoning and tool calls back apart from the
// content; these catch what it leaves in: a <think> block in the content,
// or a tool call written as text.

const (
	thinkOpen  = "<think>"
	thinkClose = "</think>"
	callOpen   = "<tool_call>"
	callClose  = "</tool_call>"
)

// splitThinking splits content into prose and the reasoning in <think>
// blocks the model wrote itself (smolbox's "tagged" style). A block opened
// and not yet closed is reasoning to the end of what has arrived. A stray
// close tag is left where it is: a model quoting the tag at the user.
func splitThinking(raw string) (text, reasoning string) {
	var parts []string
	var out strings.Builder
	cursor := 0
	for {
		open := strings.Index(raw[cursor:], thinkOpen)
		if open < 0 {
			out.WriteString(raw[cursor:])
			break
		}
		open += cursor
		out.WriteString(raw[cursor:open])
		body := open + len(thinkOpen)
		end := strings.Index(raw[body:], thinkClose)
		if end < 0 {
			parts = append(parts, raw[body:])
			break
		}
		parts = append(parts, raw[body:body+end])
		cursor = body + end + len(thinkClose)
	}
	return out.String(), strings.TrimSpace(strings.Join(parts, "\n"))
}

// streamPreview is what to show of a partial completion: the prose so far,
// its reasoning, and whether a tool call written as text has opened and not
// closed. A half-written call is withheld, never shown as prose.
type streamPreview struct {
	text, reasoning string
	pendingCall     bool
}

func previewBlocks(raw string) streamPreview {
	var rest strings.Builder
	pending := false
	cursor := 0
	for {
		open := strings.Index(raw[cursor:], callOpen)
		if open < 0 {
			rest.WriteString(raw[cursor:])
			break
		}
		open += cursor
		rest.WriteString(raw[cursor:open])
		end := strings.Index(raw[open+len(callOpen):], callClose)
		if end < 0 {
			pending = true
			break
		}
		cursor = open + len(callOpen) + end + len(callClose)
	}
	text, reasoning := splitThinking(rest.String())
	return streamPreview{text: strings.TrimSpace(text), reasoning: reasoning, pendingCall: pending}
}

var (
	stFaint   = lipgloss.NewStyle().Faint(true)
	stBold    = lipgloss.NewStyle().Bold(true)
	stUser    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("12"))
	stD1      = lipgloss.NewStyle().Foreground(lipgloss.Color("13"))
	stLLM     = lipgloss.NewStyle().Foreground(lipgloss.Color("12"))
	stCheck   = lipgloss.NewStyle().Foreground(lipgloss.Color("11"))
	stOK      = lipgloss.NewStyle().Foreground(lipgloss.Color("10"))
	stBad     = lipgloss.NewStyle().Foreground(lipgloss.Color("9"))
	stCmd     = lipgloss.NewStyle().Foreground(lipgloss.Color("14"))
	stCode    = lipgloss.NewStyle().Foreground(lipgloss.Color("215"))
	stFence   = lipgloss.NewStyle().Foreground(lipgloss.Color("252")).Background(lipgloss.Color("236"))
	stHead    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("12"))
	stThink   = lipgloss.NewStyle().Faint(true).Italic(true)
	stStatus  = lipgloss.NewStyle().Background(lipgloss.Color("236")).Foreground(lipgloss.Color("250"))
	stStatusK = lipgloss.NewStyle().Background(lipgloss.Color("236")).Foreground(lipgloss.Color("13")).Bold(true)
	stRule    = lipgloss.NewStyle().Foreground(lipgloss.Color("238"))
)

var (
	mdInline = regexp.MustCompile("`[^`\n]+`")
	mdBold   = regexp.MustCompile(`\*\*([^*\n]+)\*\*`)
	mdHead   = regexp.MustCompile(`^(#{1,6})\s+(.*)$`)
	mdBullet = regexp.MustCompile(`^(\s*)[-*+]\s+`)
)

// renderMarkdown renders the Markdown a chat model writes (fences, inline
// code, bold, headings, bullets) for a terminal of width w.
func renderMarkdown(s string, w int) string {
	if w < 20 {
		w = 20
	}
	var out []string
	fence := false
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fence = !fence
			lang := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "```"))
			if fence && lang != "" {
				out = append(out, stFaint.Render(lang))
			}
			continue
		}
		if fence {
			out = append(out, stFence.Width(w).Render(clipLine(line, w*4)))
			continue
		}
		if m := mdHead.FindStringSubmatch(line); m != nil {
			out = append(out, stHead.Width(w).Render(m[2]))
			continue
		}
		line = mdBullet.ReplaceAllString(line, "$1• ")
		line = mdInline.ReplaceAllStringFunc(line, func(c string) string { return stCode.Render(strings.Trim(c, "`")) })
		line = mdBold.ReplaceAllStringFunc(line, func(b string) string { return stBold.Render(strings.Trim(b, "*")) })
		out = append(out, lipgloss.NewStyle().Width(w).Render(line))
	}
	return strings.Join(out, "\n")
}

// renderDiff colours a unified diff.
func renderDiff(d string, w int) string {
	var out []string
	for _, l := range strings.Split(strings.TrimRight(d, "\n"), "\n") {
		l = clipLine(l, w*2)
		switch {
		case strings.HasPrefix(l, "+++"), strings.HasPrefix(l, "---"), strings.HasPrefix(l, "diff "):
			out = append(out, stBold.Render(l))
		case strings.HasPrefix(l, "+"):
			out = append(out, stOK.Render(l))
		case strings.HasPrefix(l, "-"):
			out = append(out, stBad.Render(l))
		case strings.HasPrefix(l, "@@"):
			out = append(out, stCmd.Render(l))
		default:
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

func clipLine(s string, n int) string {
	if n > 0 && len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// clipLines keeps the first n lines of s and says how many it left out.
func clipLines(s string, n int) (string, int) {
	ls := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if n <= 0 || len(ls) <= n {
		return strings.Join(ls, "\n"), 0
	}
	return strings.Join(ls[:n], "\n"), len(ls) - n
}

// lastLines keeps the last n lines of s.
func lastLines(s string, n int) string {
	ls := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(ls) > n {
		ls = ls[len(ls)-n:]
	}
	return strings.Join(ls, "\n")
}
