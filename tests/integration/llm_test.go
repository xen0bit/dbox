//go:build integration

package integration

import (
	"context"
	"testing"

	"github.com/xen0bit/dbox/internal/llm"
)

func TestLLMGrammar(t *testing.T) {
	if _, err := llm.FindModel(); err != nil {
		t.Skip(err)
	}
	ctx := context.Background()
	s, err := llm.Start(ctx, llm.ServerConfig{LogPath: t.TempDir() + "/server.log"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	t.Logf("load %v", s.Load)
	p := llm.ChatML([]llm.Message{{Role: "user", Content: "Write a shell command that counts lines containing TODO in all files under src/. Reply with the command only."}}, false, "")
	r, err := s.Complete(ctx, llm.Request{Prompt: p, MaxTokens: 64, Grammar: `root ::= [a-z] [^\n]*`, NProbs: 1, CachePrompt: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%q tokens=%d prompt=%.0fms gen=%.0fms mlp=%.3f stop=%s", r.Text, r.GeneratedTokens, r.PromptMS, r.GenerateMS, r.MeanLogProb(), r.StoppedBy)
	if r.Text == "" {
		t.Fatal("empty")
	}
}
