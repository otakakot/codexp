package classifier

import (
	"strings"
	"testing"
	"time"

	"github.com/otakakot/codexp/internal/policy"
	"github.com/otakakot/codexp/internal/session"
)

func TestDecodeCapabilityScores(t *testing.T) {
	const valid = `{"model":"large","model_hints":[{"model":"large","strength":0.8,"family":"group"}],"effort":"low","score":0,"scores":{"reasoning":0.3,"code_gen":0.4,"debugging":0,"tool_use":1}}`
	decode := func(raw string) (Decision, error) {
		return decodeDecision([]byte(raw), []string{"large"}, []string{"", "low"})
	}
	decision, err := decode(valid)
	if err != nil || decision.Scores != (policy.Scores{Reasoning: .3, CodeGen: .4, ToolUse: 1}) {
		t.Fatalf("decode = %+v, %v", decision, err)
	}
	for _, invalid := range []string{
		strings.Replace(valid, `"model_hints":[`, `"model_hints":[{"model":"large","strength":null,"family":""},`, 1),
		strings.Replace(valid, `"strength":0.8`, `"strength":2`, 1),
		strings.Replace(valid, `[{"model":"large"`, `[{"model":"unavailable"`, 1),
		strings.Replace(valid, `"score":0`, `"score":1.1`, 1),
		strings.Replace(valid, `"tool_use":1`, `"tool_use":null`, 1),
		strings.Replace(valid, `"debugging":0,`, "", 1),
		strings.Replace(valid, `"large"`, `"missing"`, 1),
		strings.Replace(valid, `"low"`, `"unknown"`, 1),
	} {
		if _, err := decode(invalid); err == nil {
			t.Errorf("accepted %s", invalid)
		}
	}
}

func TestPlanPreservesOnlyWarmAvailableRoot(t *testing.T) {
	p := policy.Default()
	now := time.Unix(1000, 0)
	available := []string{"small", "large"}
	state := &session.State{HistoryBytes: p.HistoryScale}
	prev, ok := Plan(p, "standard", Decision{Model: "small", Score: .4}, available, "small", state, now)
	if !ok {
		t.Fatal("no initial plan")
	}
	state.Record(prev, .4)
	state.Complete(now)
	for _, tc := range []struct {
		name   string
		offset time.Duration
		models []string
		score  float64
		want   string
	}{
		{"warm", time.Second, available, .41, "small"},
		{"task change", time.Second, available, .95, "large"},
		{"expired", time.Hour, available, .41, "large"},
		{"removed from pool", time.Second, []string{"large"}, .41, "large"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, ok := Plan(p, "standard", Decision{Model: "large", Score: tc.score}, tc.models, "small", state, now.Add(tc.offset))
			if !ok || plan.Root.Model != tc.want {
				t.Fatalf("plan = %+v, ok = %t", plan, ok)
			}
		})
	}
}

func TestPlanWithAdvertisedModelHints(t *testing.T) {
	p := policy.Default()
	decision := Decision{
		Model: "x-81", Scores: policy.Scores{Debugging: .8},
		Hints: []ModelHint{{Model: "x-81", Strength: new(.9)}, {Model: "x-26", Strength: new(.3)}},
	}
	route := func(ids ...string) policy.Plan {
		t.Helper()
		plan, ok := Plan(p, "high", decision, ids, "", &session.State{}, time.Now())
		if !ok {
			t.Fatal("expected a route")
		}
		return plan
	}
	if plan := route("x-12", "x-81", "x-26"); plan.Pattern != policy.Cascade || plan.Draft.Model != "x-26" || plan.Root.Model != "x-81" {
		t.Fatalf("unexpected cascade: %+v", plan)
	}
	if len(p.Models) != 0 {
		t.Fatal("turn metadata leaked into the default policy")
	}
	if plan := route("x-81", "x-12"); plan.Pattern != policy.Single {
		t.Fatalf("used a missing or unknown draft: %+v", plan)
	}
	p.Models = map[string]policy.Model{"x-26": {Family: "group", Strength: new(.95)}}
	if plan := route("x-81", "x-26"); plan.Pattern != policy.Single {
		t.Fatalf("overrode configured strength: %+v", plan)
	}
}

func TestCritiqueUsesAdvertisedFamilies(t *testing.T) {
	decision := Decision{
		Model: "x-81", Scores: policy.Scores{Reasoning: .9, CodeGen: .8},
		Hints: []ModelHint{
			{Model: "x-81", Family: "Group A"}, {Model: "x-26", Family: "group a"},
			{Model: "x-97", Family: "group b"},
		},
	}
	ids := []string{"x-81", "x-26", "x-05", "x-97"}
	plan, ok := Plan(policy.Default(), "max", decision, ids, "", &session.State{}, time.Now())
	if !ok || plan.Pattern != policy.Critique || len(plan.Critics) != 1 || plan.Critics[0].Model != "x-97" {
		t.Fatalf("unexpected reviewers: %+v", plan)
	}
}
