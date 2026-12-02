package llm

import "testing"

func TestParseChatMLRoundTrip(t *testing.T) {
	msgs := []Message{{Role: "system", Content: "S\nline"}, {Role: "user", Content: "U"}, {Role: "assistant", Content: "A"}, {Role: "tool", Content: "out"}}
	for _, think := range []bool{false, true} {
		got, th, pre, ok := ParseChatML(ChatML(msgs, think, "PRE"))
		if !ok || th != think || pre != "PRE" || len(got) != len(msgs) {
			t.Fatalf("think=%v: ok=%v think=%v pre=%q msgs=%v", think, ok, th, pre, got)
		}
		for i := range msgs {
			if got[i] != msgs[i] {
				t.Errorf("msg %d: got %+v want %+v", i, got[i], msgs[i])
			}
		}
	}
	if _, _, _, ok := ParseChatML("plain"); ok {
		t.Error("plain text parsed as ChatML")
	}
}
