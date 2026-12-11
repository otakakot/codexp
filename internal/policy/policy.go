// Package policy resolves ordered routing rules against live adapter choices.
package policy

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strings"
	"time"
)

//go:embed default.json
var defaults []byte

const (
	Single   = "single"
	Cascade  = "cascade"
	Critique = "critique"
)

var levels = []string{"fast", "standard", "high", "max"}

type Scores struct {
	Reasoning float64 `json:"reasoning"`
	CodeGen   float64 `json:"code_gen"`
	Debugging float64 `json:"debugging"`
	ToolUse   float64 `json:"tool_use"`
}

func (s Scores) peak() float64 { return max(s.Reasoning, s.CodeGen, s.Debugging, s.ToolUse) }

type Role struct {
	Model  string `json:"model"`
	Family string `json:"-"`
	Effort string `json:"effort,omitempty"`
}

type Plan struct {
	RuleID, Pattern    string
	Root, Draft, Judge Role
	Critics            []Role
}

// Prices are expressed per million input tokens in the same currency.
type Prices struct {
	Input  float64 `json:"input"`
	Cached float64 `json:"cached"`
}

type Model struct {
	Family        string   `json:"family"`
	Strength      *float64 `json:"strength,omitempty"` // 0 = smallest, 1 = strongest
	Prices        *Prices  `json:"prices,omitempty"`
	Local         bool     `json:"local,omitempty"`
	ContextWindow int      `json:"context_window,omitempty"` // advertised capacity in tokens, 0 = unknown
}

type Rule struct {
	ID      string             `json:"id"`
	Levels  []string           `json:"levels"`
	Min     map[string]float64 `json:"min,omitempty"`
	Max     map[string]float64 `json:"max,omitempty"`
	Pattern string             `json:"pattern"`
	Root    Role               `json:"root"`
	Draft   Role               `json:"draft,omitempty"`
	Judge   Role               `json:"judge,omitempty"`
	Critics []Role             `json:"critics,omitempty"`
}

type Policy struct {
	Version         int                 `json:"version"`
	CacheTTLSeconds int                 `json:"cache_ttl_seconds"`
	SwitchThreshold float64             `json:"switch_threshold"`
	HistoryScale    int                 `json:"history_scale_bytes"`
	SwitchWeights   map[string]float64  `json:"switch_weights"`
	CostWeights     map[string]float64  `json:"cost_weights"`
	Allowlist       map[string][]string `json:"allowlist"`
	Models          map[string]Model    `json:"models"`
	LocalRouting    bool                `json:"local_routing"`
	Rules           []Rule              `json:"rules"`
}

func decode(data []byte, p *Policy) error {
	if !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		return fmt.Errorf("routing policy must be a JSON object")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(p); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return fmt.Errorf("routing policy must contain one JSON object")
	}
	return nil
}

func Default() Policy {
	var p Policy
	if err := decode(defaults, &p); err != nil {
		panic(err)
	}
	return p
}

func Load(path string) (Policy, error) {
	p := Default()
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return Policy{}, err
		}
		// Replace the ordered table in full. Reusing existing slice elements
		// would keep fields omitted by a replacement rule.
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(data, &fields); err != nil {
			return Policy{}, err
		}
		for key := range fields {
			if strings.EqualFold(key, "rules") {
				p.Rules = nil
			}
		}
		if err := decode(data, &p); err != nil {
			return Policy{}, err
		}
	}
	if err := p.validate(); err != nil {
		return Policy{}, fmt.Errorf("invalid routing policy: %w", err)
	}
	return p, nil
}

func (p Policy) validate() error {
	if p.Version != 1 || p.CacheTTLSeconds <= 0 || int64(p.CacheTTLSeconds) > int64(math.MaxInt64)/int64(time.Second) || p.HistoryScale <= 0 || p.SwitchThreshold < 0 || p.SwitchThreshold > 1 {
		return fmt.Errorf("expected version 1, positive cache TTL and history scale, and switch_threshold between 0 and 1")
	}
	for _, weights := range []map[string]float64{p.SwitchWeights, p.CostWeights} {
		for level, weight := range weights {
			if !slices.Contains(levels, level) || weight < 0 {
				return fmt.Errorf("invalid weight for level %q", level)
			}
		}
		for _, level := range levels {
			if _, ok := weights[level]; !ok {
				return fmt.Errorf("missing weight for level %q", level)
			}
		}
	}
	for id, m := range p.Models {
		if strings.TrimSpace(id) == "" || strings.HasPrefix(id, "$") || strings.TrimSpace(m.Family) == "" || m.ContextWindow < 0 || (m.Strength != nil && (*m.Strength < 0 || *m.Strength > 1)) || (m.Prices != nil && (m.Prices.Cached < 0 || m.Prices.Input < m.Prices.Cached)) {
			return fmt.Errorf("invalid model %q", id)
		}
	}
	for level, ids := range p.Allowlist {
		if !slices.Contains(levels, level) {
			return fmt.Errorf("unknown allowlist level %q", level)
		}
		for _, id := range ids {
			if _, ok := p.Models[id]; !ok {
				return fmt.Errorf("allowlist references unknown model %q", id)
			}
		}
	}
	seen := map[string]bool{}
	total := map[string]bool{}
	for _, r := range p.Rules {
		if strings.TrimSpace(r.ID) == "" || seen[r.ID] || strings.HasSuffix(r.ID, ".fallback") {
			return fmt.Errorf("invalid or duplicate rule id %q", r.ID)
		}
		seen[r.ID] = true
		if len(r.Levels) == 0 {
			return fmt.Errorf("rule %q has no levels", r.ID)
		}
		for _, level := range r.Levels {
			if !slices.Contains(levels, level) || (level == "fast" && r.Pattern != Single) {
				return fmt.Errorf("rule %q invalid for level %q", r.ID, level)
			}
			if r.Pattern == Single && len(r.Min)+len(r.Max) == 0 {
				total[level] = true
			}
		}
		for _, bounds := range []map[string]float64{r.Min, r.Max} {
			for dim, v := range bounds {
				if !knownDimension(dim) || v < 0 || v > 1 {
					return fmt.Errorf("rule %q invalid threshold for %q", r.ID, dim)
				}
				if hi, ok := r.Max[dim]; ok && r.Min[dim] > hi {
					return fmt.Errorf("rule %q contradictory bounds for %q", r.ID, dim)
				}
			}
		}
		if err := p.validateRoles(r); err != nil {
			return fmt.Errorf("rule %q: %w", r.ID, err)
		}
	}
	for _, level := range levels {
		if !total[level] {
			return fmt.Errorf("level %q needs an unconditional single rule", level)
		}
	}
	return nil
}

func knownDimension(dim string) bool {
	switch dim {
	case "reasoning", "code_gen", "debugging", "tool_use":
		return true
	}
	return false
}

func (p Policy) validateRoles(r Rule) error {
	roles := []Role{r.Root}
	switch r.Pattern {
	case Single:
		if r.Draft != (Role{}) || r.Judge != (Role{}) || len(r.Critics) > 0 {
			return fmt.Errorf("single must have only a root")
		}
	case Cascade:
		if len(r.Critics) > 0 {
			return fmt.Errorf("cascade cannot have critics")
		}
		roles = append(roles, r.Draft, r.Judge)
	case Critique:
		if r.Draft != (Role{}) || r.Judge != (Role{}) || len(r.Critics) < 1 || len(r.Critics) > 3 {
			return fmt.Errorf("critique requires one to three critics")
		}
	default:
		return fmt.Errorf("unknown pattern %q", r.Pattern)
	}
	for _, role := range roles {
		if err := p.validateRole(role); err != nil {
			return err
		}
	}
	seen := map[string]bool{}
	for _, role := range r.Critics {
		if role.Model == "$critics" && len(r.Critics) == 1 {
			continue
		}
		if err := p.validateRole(role); err != nil {
			return err
		}
		sameFamily := p.family(role.Model) != "" && p.family(role.Model) == p.family(r.Root.Model)
		if seen[role.Model] || role.Model == r.Root.Model || sameFamily {
			return fmt.Errorf("critics must be distinct and outside the root family")
		}
		seen[role.Model] = true
	}
	if r.Pattern == Cascade {
		if r.Root.Model == r.Draft.Model || !p.canEscalate(r.Draft.Model, r.Root.Model) {
			return fmt.Errorf("cascade requires a stronger repair root than its draft")
		}
	}
	return nil
}

func (p Policy) validateRole(role Role) error {
	switch role.Model {
	case "$selected", "$efficient", "$local":
		return nil
	}
	if _, ok := p.Models[role.Model]; !ok {
		return fmt.Errorf("unknown role model %q", role.Model)
	}
	return nil
}

// An explicit model pair can express the intended escalation when the
// available metadata lacks comparable strength information.
func (p Policy) canEscalate(draft, root string) bool {
	draftStrength, rootStrength := p.Models[draft].Strength, p.Models[root].Strength
	return draftStrength == nil || rootStrength == nil || *draftStrength < *rootStrength
}

func (p Policy) Keep(lastActive, now time.Time, historyBytes int, previous, next float64) bool {
	return p.KeepRoot("standard", "", "", lastActive, now, historyBytes, previous, next)
}

// KeepRoot estimates cache warmth from the last completed turn. With prices,
// the score margin scales with estimated tokens and incremental cache cost.
// Without prices the configured history scale provides a bounded approximation.
func (p Policy) KeepRoot(level, current, next string, lastActive, now time.Time, historyBytes int, previous, score float64) bool {
	if p.SwitchThreshold == 0 || lastActive.IsZero() || now.Before(lastActive) || now.Sub(lastActive) >= time.Duration(p.CacheTTLSeconds)*time.Second {
		return false
	}
	margin := min(1, float64(historyBytes)/float64(p.HistoryScale))
	from, to := p.Models[current].Prices, p.Models[next].Prices
	if current != next && from != nil && to != nil {
		margin = float64(historyBytes) / 4 / 1e6 * (to.Input - from.Cached)
	}
	return math.Abs(score-previous) <= p.SwitchThreshold*p.SwitchWeights[level]*margin
}
