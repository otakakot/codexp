// Package session tracks the conversation context visible on an ACP connection.
package session

import (
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/otakakot/codexp/internal/policy"
)

// Turn contains bounded excerpts for classification. Tool arguments and results
// can be large or sensitive, so only tool titles are retained.
type Turn struct {
	User      string   `json:"user"`
	Assistant string   `json:"assistant,omitempty"`
	Tools     []string `json:"tools,omitempty"`
}

// State belongs to one ACP session and is updated by the proxy's event loop.
type State struct {
	LastActive   time.Time
	LastScore    float64
	LastPlan     policy.Plan
	HistoryBytes int

	turns []Turn
}

// ObserveRoot invalidates the old root's cache estimate. The conversation
// history still exists on the adapter after a model change.
func (s *State) ObserveRoot(model string) {
	if model != s.LastPlan.Root.Model {
		s.LastPlan = policy.Plan{}
		s.LastActive = time.Time{}
	}
}

// ObserveUsage calibrates the history estimate from an adapter's context token
// count. The policy uses four bytes per token when estimating switching cost.
func (s *State) ObserveUsage(tokens int) {
	if tokens >= 0 && tokens <= math.MaxInt/4 {
		s.HistoryBytes = tokens * 4
	}
}

// Compacted marks a natural switching boundary even if the current turn
// subsequently finishes within the old root's TTL.
func (s *State) Compacted() {
	s.LastPlan = policy.Plan{}
	s.LastActive = time.Time{}
	s.HistoryBytes = 0
}

func (s *State) Record(plan policy.Plan, score float64) {
	s.LastPlan = plan
	s.LastScore = score
}

func (s *State) Complete(now time.Time) {
	s.LastActive = now
}

// Begin records a dispatched user turn. A zero history limit suppresses
// classifier excerpts while still accounting for the cache-rebuild cost.
func (s *State) Begin(prompt string, historyLimit int) {
	s.addBytes(len(prompt))
	if historyLimit == 0 {
		s.turns = nil
		return
	}
	if len(s.turns) >= historyLimit {
		s.turns = slices.Delete(s.turns, 0, len(s.turns)-historyLimit+1)
	}
	s.turns = append(s.turns, Turn{User: prefix(prompt, 2000)})
}

func (s *State) ObserveAssistant(text string) {
	s.addBytes(len(text))
	if len(s.turns) == 0 {
		return
	}
	turn := &s.turns[len(s.turns)-1]
	turn.Assistant += prefix(text, 2000-len(turn.Assistant))
}

func (s *State) ObserveTool(title string) {
	s.addBytes(len(title))
	if title == "" || len(s.turns) == 0 {
		return
	}
	turn := &s.turns[len(s.turns)-1]
	title = prefix(title, 256)
	if len(turn.Tools) < 8 && !slices.Contains(turn.Tools, title) {
		turn.Tools = append(turn.Tools, title)
	}
}

// Recent returns an independent snapshot suitable for asynchronous classification.
func (s *State) Recent() []Turn {
	turns := slices.Clone(s.turns)
	for i := range turns {
		turns[i].Tools = slices.Clone(turns[i].Tools)
	}
	return turns
}

func (s *State) addBytes(count int) {
	s.HistoryBytes += min(count, math.MaxInt-s.HistoryBytes)
}

func prefix(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return strings.Clone(text[:limit])
}
