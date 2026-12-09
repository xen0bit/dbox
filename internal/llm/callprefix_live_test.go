package llm

import (
	"context"
	"os"
	"testing"
)

// DBOX_LLM_URL=http://127.0.0.1:9977 go test ./internal/llm -run CallPrefixLive -v
func TestCallPrefixLive(t *testing.T) {
	url := os.Getenv("DBOX_LLM_URL")
	if url == "" {
		t.Skip("set DBOX_LLM_URL")
	}
	c := &Client{URL: url}
	tools := []Tool{{Name: "decision", Description: "d", Params: map[string]any{"type": "object", "properties": map[string]any{"id": map[string]any{"type": "integer"}}, "required": []string{"id"}}}}
	p, s, err := c.CallPrefix(context.Background(), tools, "decision", "id")
	t.Logf("prefix %q stop %q err %v", p, s, err)
	if err != nil {
		t.Fatal(err)
	}
	r, err := c.ChatWith(context.Background(), []Msg{{Role: "user", Content: "run the tests\n\n<fast_decisions>\n1. bash: go test ./...\n2. bash: ls\n</fast_decisions>"}}, tools, 0.7, 1, 40, Extra{Prefill: p, Stop: []string{s}})
	t.Logf("%+v %v", r, err)
	if err != nil || len(r.Calls) != 1 || r.Calls[0].Name != "decision" {
		t.Fatal("no forced call")
	}
}
