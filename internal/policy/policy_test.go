package policy

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDefaultKeepsWarmRootOnEqualScores(t *testing.T) {
	now := time.Now()
	if !Default().Keep(now, now, 12000, .5, .5) {
		t.Fatal("default policy discarded a warm root")
	}
}

func TestKeep(t *testing.T) {
	p := Default()
	p.SwitchThreshold = .2
	now := time.Unix(1000, 0)
	for _, tc := range []struct {
		name       string
		active     time.Time
		history    int
		prev, next float64
		keep       bool
	}{
		{"warm small change", now.Add(-time.Minute), 12000, .5, .6, true},
		{"warm large change", now.Add(-time.Minute), 12000, .2, .8, false},
		{"short history", now.Add(-time.Minute), 1000, .5, .6, false},
		{"expired", now.Add(-5 * time.Minute), 12000, .5, .6, false},
		{"unknown", time.Time{}, 12000, .5, .5, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := p.Keep(tc.active, now, tc.history, tc.prev, tc.next); got != tc.keep {
				t.Fatalf("Keep() = %v, want %v", got, tc.keep)
			}
		})
	}
}

func TestLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(path, []byte(`{"switch_threshold":0.4}`), 0600); err != nil {
		t.Fatal(err)
	}
	p, err := Load(path)
	if err != nil || p.SwitchThreshold != .4 || p.CacheTTLSeconds != 300 {
		t.Fatalf("Load() = %+v, %v", p, err)
	}
	if err := os.WriteFile(path, []byte(`{"cache_ttl_seconds":0}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("expected invalid policy error")
	}
}

func TestDefaultRouting(t *testing.T) {
	p, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{"id-a", "id-b", "id-c", "id-d", "id-e"}
	p.Models = map[string]Model{
		"id-a": {Family: "one", Strength: new(0.8)}, "id-b": {Family: "one", Strength: new(0.3)},
		"id-c": {Family: "two"}, "id-d": {Family: "three"},
	}
	root := Role{Model: ids[0], Effort: "high"}
	for _, tc := range []struct {
		level   string
		scores  Scores
		pattern string
	}{
		{"standard", Scores{Reasoning: 1, CodeGen: 1}, Single},
		{"max", Scores{Reasoning: 1}, Single},
		{"max", Scores{Reasoning: .9, CodeGen: .8}, Critique},
		{"high", Scores{Debugging: .7}, Cascade},
		{"max", Scores{}, Single},
	} {
		plan, ok := p.Select(tc.level, tc.scores, root, ids)
		if !ok || plan.Pattern != tc.pattern || plan.Root.Model != root.Model || !p.AllowsPlan(tc.level, plan, ids) {
			t.Fatalf("Select(%q, %+v) = %+v, %v", tc.level, tc.scores, plan, ok)
		}
		switch plan.Pattern {
		case Critique:
			if len(plan.Critics) != 2 || plan.Critics[0].Family != "two" || plan.Critics[1].Family != "three" || p.AllowsPlan(tc.level, plan, ids[:3]) {
				t.Fatalf("unexpected critics or stale plan: %+v", plan)
			}
		case Cascade:
			if plan.Draft.Model != "id-b" || plan.Judge.Model != "id-a" {
				t.Fatalf("unexpected cascade: %+v", plan)
			}
		}
	}
	plan, ok := p.Select("max", Scores{Reasoning: 1, CodeGen: 1}, root, ids[:2])
	if !ok || plan.Pattern != Single || plan.RuleID != "max-design.fallback" {
		t.Fatalf("missing critic: %+v", plan)
	}
}

func TestLocalModelAndAllowlist(t *testing.T) {
	p := Default()
	p.Models = map[string]Model{"device": {Family: "device", Local: true}, "cloud": {Family: "cloud"}}
	p.Allowlist = map[string][]string{"standard": {"device", "cloud"}, "high": {"device"}}
	available := []string{"unlisted", "device", "cloud"}
	preferred := Role{Model: "unlisted"}
	plan, _ := p.Select("standard", Scores{}, preferred, available)
	if plan.Root.Model != "cloud" {
		t.Fatalf("restricted fallback: %+v", plan)
	}
	p.LocalRouting = true
	plan, _ = p.Select("standard", Scores{}, preferred, available)
	if plan.Root.Model != "device" {
		t.Fatalf("expected a local root: %+v", plan)
	}
	if _, ok := p.Select("high", Scores{}, preferred, available); ok {
		t.Fatal("high effort authorized a local model")
	}
	if _, ok := p.Fallback("high", Scores{}, available); ok {
		t.Fatal("fallback bypassed restrictions")
	}
}

func TestPriceBasedSwitch(t *testing.T) {
	p := Default()
	p.Models = map[string]Model{"current": {Prices: &Prices{Input: 20, Cached: 1}}, "next": {Prices: &Prices{Input: 20, Cached: 1}}}
	now := time.Now()
	if !p.KeepRoot("standard", "current", "next", now, now, 400000, .3, .6) {
		t.Fatal("discarded an expensive warm prefix")
	}
	if p.KeepRoot("standard", "current", "next", now, now, 400, .3, .6) {
		t.Fatal("retained a cheap short prefix")
	}
}

func TestPolicySchema(t *testing.T) {
	for _, bad := range []string{
		`null`, `{"version":2}`, `{"switch_thresold":0.1}`, `{"rules":[]}`,
		`{"allowlist":{"high":["typo"]}}`, `{"rules":[{"id":"bad","levels":["max"],"min":{"unknown":0},"pattern":"single","root":{"model":"$selected"}}]}`,
		`{"models":{"x":{"family":"a","prices":{"input":1,"cached":2}}}}`,
	} {
		path := filepath.Join(t.TempDir(), "policy.json")
		if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestContextWindow(t *testing.T) {
	p := Default()
	p.Models = map[string]Model{"cloud": {Family: "a", ContextWindow: 128000}, "device": {Family: "b", Local: true, ContextWindow: 16000}, "other": {Family: "c", ContextWindow: 32000}}
	ids := []string{"cloud", "device", "other", "unknown"}
	if got := p.ContextWindow("standard", ids); got != 32000 {
		t.Fatalf("cloud limit = %d", got)
	}
	p.LocalRouting = true
	if got := p.ContextWindow("standard", ids); got != 16000 {
		t.Fatalf("local limit = %d", got)
	}
	p.Allowlist = map[string][]string{"standard": {"cloud"}}
	if got := p.ContextWindow("standard", ids); got != 128000 {
		t.Fatalf("restricted limit = %d", got)
	}
	if got := p.ContextWindow("standard", []string{"unknown"}); got != 0 {
		t.Fatalf("no known limit = %d", got)
	}
}

func TestInvalidRoles(t *testing.T) {
	light, heavy := .3, .8
	p := Default()
	p.Models = map[string]Model{"light": {Family: "OpenAI", Strength: &light}, "heavy": {Family: "openai", Strength: &heavy}}
	for _, invalid := range []Rule{
		{Pattern: Single, Root: Role{Model: "$critics"}},
		{Pattern: Cascade, Root: Role{Model: "light"}, Draft: Role{Model: "heavy"}, Judge: Role{Model: "$selected"}},
		{Pattern: Critique, Root: Role{Model: "light"}, Critics: []Role{{Model: "heavy"}}},
		{Pattern: Critique, Root: Role{Model: "$selected"}, Critics: []Role{{Model: "$critics"}, {Model: "heavy"}}},
		{Pattern: Critique, Root: Role{Model: "$selected"}, Critics: []Role{{Model: "$selected"}}},
	} {
		if err := p.validateRoles(invalid); err == nil {
			t.Fatalf("accepted roles: %+v", invalid)
		}
	}
}
