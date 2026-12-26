package routehealth

import (
	"aisense/internal/config"
	"aisense/internal/modelalias"
	"time"
)

const (
	penaltyBase = 2 * time.Minute
	penaltyMax  = 30 * time.Minute
)

func (m *Manager) Reset(up *config.Upstream) {
	if up == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.entries[identity(up)]; e != nil {
		e.Global = failure{}
		e.Models = map[string]failure{}
		e.Strikes = nil
		e.LastError = ""
	}
}

func (m *Manager) FailureRank(up *config.Upstream, model string) int {
	if up == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.entries[identity(up)]
	if e == nil {
		return 0
	}
	now := m.now()
	if active(e.Global, now) {
		return 2
	}
	if active(e.Models[modelalias.FamilyKey(model)], now) {
		return 1
	}
	return 0
}

func (m *Manager) Penalize(up *config.Upstream, model, message string) time.Duration {
	if up == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	e := m.ensure(up)
	family := modelalias.FamilyKey(model)
	if e.Strikes == nil {
		e.Strikes = map[string]int{}
	}
	strikes := e.Strikes[family]
	e.Strikes[family] = min(strikes+1, 5)
	rest := min(penaltyBase<<min(strikes, 4), penaltyMax)
	f := failure{Until: now.Add(rest), Error: safeError(message), Model: modelalias.DisplayName(model)}
	if current := e.Models[family]; current.Until.After(f.Until) {
		f.Until = current.Until
	}
	e.Models[family] = f
	e.LastFailure = now
	e.NeedsRevalidation = true
	e.LastError = f.Error
	return rest
}
