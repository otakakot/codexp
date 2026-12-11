package proxy

import (
	"strings"
	"testing"
	"time"

	"github.com/otakakot/codexp/internal/policy"
)

func TestOpaquePromptsKeepOriginalBlocks(t *testing.T) {
	for _, tc := range []struct{ name, wire string }{
		{"keyed", strings.Replace(editorPrompt, `"prompt":`, `"idempotencyKey":"same-submission","prompt":`, 1)},
		{"attached", strings.Replace(editorPrompt, `"Find the bug"}`, `"Find the bug"},{"type":"resource_link","uri":"file:///task.go"}`, 1)},
		{"large", strings.Replace(editorPrompt, "Find the bug", strings.Repeat("x", 12001), 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRoutingFixture(t, 2, "id-a", "high")
			f.p.call = newRoleCaller("unexpected-review-process")
			f.fromEditor(tc.wire)
			f.deliver(f.receive())
			if got := f.adapter.String(); got != tc.wire+"\n" {
				t.Fatal("adapter did not receive the original prompt directly")
			}
		})
	}
}

func TestUsageAndIdleStateUpdates(t *testing.T) {
	f := newRoutingFixture(t, 2, "id-a", "high")
	f.p.policy.Models = map[string]policy.Model{"id-b": {Family: "openai", ContextWindow: 32000}}
	f.fromAdapter(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"usage_update","used":1024,"size":128000,"_meta":{"extra":true}}}}`)
	s := f.p.sessions["s"]
	if s.HistoryBytes != 4096 || !strings.Contains(f.editor.String(), `"size":32000`) || !strings.Contains(f.editor.String(), `"_meta":{"extra":true}`) {
		t.Fatalf("usage mismatch: %s", f.editor.String())
	}
	s.Record(policy.Plan{Pattern: policy.Single, Root: policy.Role{Model: "id-a"}}, .5)
	s.Complete(time.Now())
	f.fromAdapter(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"compaction_update","status":"completed"}}}`)
	if s.LastPlan.Root.Model != "" || s.HistoryBytes != 0 {
		t.Fatal("kept stale plan after completed compaction")
	}
	s.running = true
	f.fromAdapter(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"state_update","state":"idle","stopReason":"error","error":{"code":429}}}}`)
	now := time.Now()
	if !s.LastActive.IsZero() || f.p.health.Available("id-a", now) || !f.p.health.Available("id-a", now.Add(time.Minute)) {
		t.Fatal("upstream rate limit did not produce a temporary cooldown")
	}
}

func TestRejectReservedEffort(t *testing.T) {
	f := newRoutingFixture(t, 1, "id-b", "low")
	if err := Run(f.ctx, []string{"--effort", "fast"}, strings.NewReader(""), &f.editor, &f.adapter); err == nil || !strings.Contains(err.Error(), "effort") {
		t.Fatalf("reserved effort flag: %v", err)
	}
}

// Private advice must be removed even when a session's history is being
// replayed before the proxy receives its configuration options.
func TestReplayedUserMessage(t *testing.T) {
	f := newRoutingFixture(t, 2, "id-a", "high")
	block, err := adviceBlock("review from another session")
	if err != nil {
		t.Fatal(err)
	}
	const userBlock = `{"type":"text","text":"original"}`
	f.fromAdapter(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"resuming","update":{"sessionUpdate":"user_message","messageId":"m","content":[` + userBlock + "," + string(block) + `]}}}`)
	if out := f.editor.String(); strings.Contains(out, "review") || !strings.Contains(out, "original") || !strings.Contains(out, `"messageId":"m"`) {
		t.Fatalf("unexpected replay: %s", out)
	}
}
