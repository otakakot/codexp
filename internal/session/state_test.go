package session

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/otakakot/codexp/internal/policy"
)

func TestStateBoundsSnapshotsAndKeepsHistoryAfterSwitch(t *testing.T) {
	var s State
	prompt := strings.Repeat("設", 900)
	s.Begin("old turn", 1)
	s.Begin(prompt, 1)
	s.ObserveAssistant(prompt)
	s.ObserveTool("read")
	snapshot := s.Recent()
	snapshot[0].Tools[0] = "changed"
	turns := s.Recent()
	if len(turns) != 1 || len(turns[0].User) > 2000 || len(turns[0].Assistant) > 2000 ||
		!utf8.ValidString(turns[0].User) || !utf8.ValidString(turns[0].Assistant) || turns[0].Tools[0] != "read" {
		t.Fatalf("unexpected recent turns: %+v", turns)
	}
	s.Record(policy.Plan{Root: policy.Role{Model: "first"}}, .5)
	s.Complete(time.Unix(1000, 0))
	s.ObserveRoot("first")
	if s.LastActive.IsZero() {
		t.Fatal("unchanged option invalidated cache")
	}
	s.ObserveRoot("second")
	if !s.LastActive.IsZero() || s.LastPlan.Root.Model != "" || s.HistoryBytes != len("old turn")+len(prompt)*2+len("read") {
		t.Fatalf("root change corrupted session state: %+v", s)
	}
	s.Begin("no history", 0)
	if len(s.Recent()) > 0 {
		t.Fatal("history retained with --history 0")
	}
}

func TestReportedUsageAndCompaction(t *testing.T) {
	var s State
	s.Record(policy.Plan{Root: policy.Role{Model: "root"}}, .4)
	s.Complete(time.Now())
	s.Begin("task", 1)
	s.ObserveUsage(3000)
	if s.HistoryBytes != 12000 {
		t.Fatal("ignored reported context length")
	}
	s.Compacted()
	s.Complete(time.Now())
	if s.HistoryBytes != 0 || s.LastPlan.Root.Model != "" || len(s.Recent()) != 1 {
		t.Fatal("compaction should clear old routing cost while retaining conversational excerpts")
	}
}
