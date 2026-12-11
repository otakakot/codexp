package policy

import (
	"math"
	"slices"
	"strings"
)

// Candidates intersects policy permissions with the choices observed for this
// session. A present, empty allowlist deliberately denies every model.
func (p Policy) Candidates(level string, available []string) []string {
	if !slices.Contains(levels, level) {
		return nil
	}
	allow, restricted := p.Allowlist[level]
	var ids []string
	for _, id := range available {
		if id == "" || slices.Contains(ids, id) || (restricted && !slices.Contains(allow, id)) {
			continue
		}
		if p.Models[id].Local && (level != "standard" || !p.LocalRouting) {
			continue
		}
		ids = append(ids, id)
	}
	return ids
}

// ContextWindow returns the smallest known capacity of the allowed advertised
// candidates. Zero leaves the adapter's own limit in effect.
func (p Policy) ContextWindow(level string, advertised []string) int {
	window := 0
	for _, model := range p.Candidates(level, advertised) {
		size := p.Models[model].ContextWindow
		if size > 0 && (window == 0 || size < window) {
			window = size
		}
	}
	return window
}

func (s Scores) within(low, high map[string]float64) bool {
	for dim, value := range map[string]float64{"reasoning": s.Reasoning, "code_gen": s.CodeGen, "debugging": s.Debugging, "tool_use": s.ToolUse} {
		if value < low[dim] {
			return false
		}
		if ceiling, ok := high[dim]; ok && value > ceiling {
			return false
		}
	}
	return true
}

func (p Policy) family(id string) string {
	return strings.ToLower(strings.TrimSpace(p.Models[id].Family))
}

func (p Policy) strength(id string) float64 {
	if strength := p.Models[id].Strength; strength != nil {
		return *strength
	}
	return 0.7
}

func (p Policy) Fallback(level string, scores Scores, available []string) (Role, bool) {
	ids := p.Candidates(level, available)
	if len(ids) == 0 {
		return Role{}, false
	}
	// Compare relative prices only when all candidates have a price. Otherwise
	// use model size as the same cost approximation for every candidate.
	var maxPrice float64
	allPriced := true
	for _, id := range ids {
		if price := p.Models[id].Prices; price != nil {
			maxPrice = max(maxPrice, price.Input)
		} else {
			allPriced = false
		}
	}
	bestRank := math.Inf(1)
	best := ""
	for _, id := range ids {
		strength := p.strength(id)
		cost := strength
		if allPriced {
			cost = 0
			if maxPrice > 0 {
				cost = p.Models[id].Prices.Input / maxPrice
			}
		}
		rank := math.Abs(scores.peak()-strength) + cost*p.CostWeights[level]
		if rank < bestRank {
			bestRank, best = rank, id
		}
	}
	return Role{Model: best, Family: p.family(best)}, true
}

func (p Policy) resolve(spec, preferred Role, ids []string) Role {
	id := spec.Model
	switch id {
	case "$selected":
		id = preferred.Model
	case "$efficient", "$local":
		id = ""
		for _, candidate := range ids {
			if spec.Model == "$local" && !p.Models[candidate].Local {
				continue
			}
			candidateStrength, currentStrength := p.Models[candidate].Strength, p.Models[id].Strength
			if id == "" || (candidateStrength != nil && (currentStrength == nil || *candidateStrength < *currentStrength)) {
				id = candidate
			}
		}
	}
	if !slices.Contains(ids, id) {
		return Role{}
	}
	effort := spec.Effort
	if id == preferred.Model && effort == "" {
		effort = preferred.Effort
	}
	return Role{Model: id, Family: p.family(id), Effort: effort}
}

func (p Policy) reviewers(specs []Role, root, preferred Role, ids []string) []Role {
	if root.Family == "" {
		return nil
	}
	var critics []Role
	seen := map[string]bool{}
	for _, spec := range specs {
		if spec.Model == "$critics" {
			for _, id := range ids {
				family := p.family(id)
				if family != "" && family != root.Family && !seen[family] {
					critics = append(critics, Role{Model: id, Family: family, Effort: spec.Effort})
					seen[family] = true
					if len(critics) == 3 {
						break
					}
				}
			}
			break
		}
		role := p.resolve(spec, preferred, ids)
		if role.Family == "" || role.Family == root.Family || seen[role.Model] {
			return nil
		}
		critics = append(critics, role)
		seen[role.Model] = true
	}
	return critics
}

func (p Policy) Select(level string, scores Scores, preferred Role, available []string) (Plan, bool) {
	ids := p.Candidates(level, available)
	if len(ids) == 0 {
		return Plan{}, false
	}
	for _, r := range p.Rules {
		if !slices.Contains(r.Levels, level) || !scores.within(r.Min, r.Max) {
			continue
		}
		root := p.resolve(r.Root, preferred, ids)
		if r.Root.Model == "$local" && root.Model == "" {
			continue
		}
		plan := Plan{RuleID: r.ID, Pattern: r.Pattern, Root: root}
		if root.Model != "" {
			switch r.Pattern {
			case Single:
				return plan, true
			case Cascade:
				plan.Draft = p.resolve(r.Draft, preferred, ids)
				plan.Judge = p.resolve(r.Judge, preferred, ids)
				knownStrengths := p.Models[plan.Draft.Model].Strength != nil && p.Models[root.Model].Strength != nil
				if plan.Draft.Model != "" && plan.Draft.Model != root.Model && plan.Judge.Model != "" && p.canEscalate(plan.Draft.Model, root.Model) && (r.Draft.Model != "$efficient" || knownStrengths) {
					return plan, true
				}
			case Critique:
				plan.Critics = p.reviewers(r.Critics, root, preferred, ids)
				if len(plan.Critics) > 0 {
					return plan, true
				}
			}
		}
		role, _ := p.Fallback(level, scores, ids)
		if role.Model == preferred.Model {
			role.Effort = preferred.Effort
		}
		return Plan{RuleID: r.ID + ".fallback", Pattern: Single, Root: role}, true
	}
	return Plan{}, false
}

// AllowsPlan checks a previously issued plan before reusing its root and shape
// across turns. Thresholds need not still match, but every role must remain
// allowed and advertised and the rule must be enabled at this level.
func (p Policy) AllowsPlan(level string, plan Plan, available []string) bool {
	ids := p.Candidates(level, available)
	if !slices.Contains(ids, plan.Root.Model) {
		return false
	}
	for _, r := range p.Rules {
		if !slices.Contains(r.Levels, level) {
			continue
		}
		if plan.Pattern == Single && plan.RuleID == r.ID+".fallback" {
			return true
		}
		if plan.RuleID != r.ID || plan.Pattern != r.Pattern {
			continue
		}
		switch plan.Pattern {
		case Single:
			return true
		case Cascade:
			return slices.Contains(ids, plan.Draft.Model) && slices.Contains(ids, plan.Judge.Model)
		case Critique:
			for _, role := range plan.Critics {
				if !slices.Contains(ids, role.Model) {
					return false
				}
			}
			return len(plan.Critics) > 0
		}
	}
	return false
}
