package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, l := range []string{
			`{"choices":[{"delta":{"reasoning_content":"hmm"}}]}`,
			`{"choices":[{"delta":{"content":"Hel"}}]}`,
			`{"choices":[{"delta":{"content":"lo"}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"run","arguments":"{\"cmd\":"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"ls\"}"}}]}}]}`,
			`{"choices":[],"usage":{"completion_tokens":7,"prompt_tokens":40}}`,
		} {
			w.Write([]byte("data: " + l + "\n\n"))
		}
		w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()
	var got []string
	ctx := WithStream(context.Background(), func(d Delta) { got = append(got, d.Kind+":"+d.Name+":"+d.Text) })
	r, err := (&Client{URL: srv.URL}).Chat(ctx, []Msg{{Role: "user", Content: "hi"}}, nil, 0, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if r.Text != "Hello" || len(r.Calls) != 1 || r.Calls[0].Args != `{"cmd":"ls"}` || r.Calls[0].ID != "c1" || r.GenTokens != 7 || r.PromptTokens != 40 {
		t.Fatalf("reply %+v", r)
	}
	if strings.Join(got, "|") != `reasoning::hmm|content::Hel|content::lo|call:run:{"cmd":|call::"ls"}` {
		t.Fatalf("deltas %q", got)
	}
}
