package main

import "testing"

func TestPreviewBlocks(t *testing.T) {
	for _, c := range []struct {
		raw, text, reasoning string
		pending              bool
	}{
		{"Hello", "Hello", "", false},
		{"<think>hmm</think>Answer", "Answer", "hmm", false},
		{"<think>still going", "", "still going", false},
		{"Let me look.<tool_call>{\"name\":\"run\"", "Let me look.", "", true},
		{"a<tool_call>x</tool_call>b", "ab", "", false},
		{"quoting </think> here", "quoting </think> here", "", false},
	} {
		p := previewBlocks(c.raw)
		if p.text != c.text || p.reasoning != c.reasoning || p.pendingCall != c.pending {
			t.Errorf("previewBlocks(%q) = %+v, want text %q reasoning %q pending %v", c.raw, p, c.text, c.reasoning, c.pending)
		}
	}
}
