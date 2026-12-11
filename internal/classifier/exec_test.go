package classifier

import (
	"strings"
	"testing"
)

func TestReadUsageAfterLargeEvents(t *testing.T) {
	stream := strings.Join([]string{
		strings.Repeat("x", 1024*128),
		`{"type":"turn.completed","usage":{"input_tokens":13,"cached_input_tokens":8,"output_tokens":3}}`,
		`{"type":"item.completed","usage":{"output_tokens":999}}`,
		`{"type":"turn.completed","usage":{"input_tokens":4,"output_tokens":2}}`,
	}, "\n")
	got := readUsage(strings.NewReader(stream))
	want := Usage{Reported: true, InputTokens: 17, CachedInputTokens: 8, OutputTokens: 5}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}
