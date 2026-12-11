// Package health tracks observed model failures without sending additional requests.
package health

import (
	"sync"
	"time"
)

// Monitor opens a circuit briefly after a model call fails. After the cooldown
// the next request can try the model again. The zero value is ready for use.
type Monitor struct {
	mu    sync.Mutex
	until map[string]time.Time
}

func (m *Monitor) Failed(model string, now time.Time) {
	if model == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.until == nil {
		m.until = make(map[string]time.Time)
	}
	m.until[model] = now.Add(time.Minute)
}

func (m *Monitor) Available(model string, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if now.Before(m.until[model]) {
		return false
	}
	delete(m.until, model)
	return true
}
