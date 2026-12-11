package proxy

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestFilterAdviceEcho(t *testing.T) {
	marked, err := adviceBlock("a private draft")
	if err != nil {
		t.Fatal(err)
	}
	var note struct{ Text string }
	if err := json.Unmarshal(marked, &note); err != nil {
		t.Fatal(err)
	}
	plain, _ := json.Marshal(map[string]string{"type": "text", "text": note.Text})
	merged, _ := json.Marshal(map[string]string{"type": "text", "text": "user request\n" + note.Text})
	user := json.RawMessage(`{"type":"text","text":"user request"}`)
	full, _ := json.Marshal([]json.RawMessage{user, marked, plain})
	test := func(kind string, content json.RawMessage) ([]byte, []byte) {
		params, _ := json.Marshal(map[string]any{"sessionId": "replay", "update": map[string]any{"sessionUpdate": kind, "content": content, "messageId": "original"}})
		frame, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": json.RawMessage(params)})
		return frame, filterAdviceEcho(frame, params)
	}
	for _, block := range []json.RawMessage{marked, plain} {
		if _, got := test("user_message_chunk", block); got != nil {
			t.Fatalf("private block visible: %s", got)
		}
	}
	for _, tc := range []struct {
		kind    string
		content json.RawMessage
	}{
		{"user_message_chunk", merged},
		{"user_message", full},
	} {
		_, result := test(tc.kind, tc.content)
		if bytes.Contains(result, []byte("private")) || bytes.Contains(result, []byte(advicePrefix)) ||
			!bytes.Contains(result, []byte("user request")) || !bytes.Contains(result, []byte(`"messageId":"original"`)) {
			t.Fatalf("invalid visible message: %s", result)
		}
	}
	fake, _ := json.Marshal(map[string]string{"type": "text", "text": advicePrefix + "fake>\nuser text"})
	for _, tc := range []struct {
		kind    string
		content json.RawMessage
	}{
		{"agent_message_chunk", marked},
		{"user_message_chunk", fake},
		{"user_message_chunk", user},
	} {
		original, result := test(tc.kind, tc.content)
		if !bytes.Equal(original, result) {
			t.Fatalf("unexpected change: %s", result)
		}
	}
}
