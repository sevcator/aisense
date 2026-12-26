package proxy

import (
	"aisense/internal/config"
	"aisense/internal/modelalias"
)

// A recent success is a fallback when no timing is known. Fresh useful-start
// measurements choose among equivalent raw spellings on the same endpoint.
// Keep forced routes, thinking modes and requested variant classes intact.
func (p *Proxy) fastestEquivalentModelRoute(up *config.Upstream, requested, remembered string, valid map[string]bool) string {
	if remembered == "" || len(valid) < 2 || p.Health == nil || len(modelalias.ForcedCandidates(requested)) > 0 {
		return remembered
	}
	best := remembered
	bestTiming := p.Health.StartTiming(up, best)
	measured := bestTiming.Samples > 0 && p.rawRouteReady(up, best)
	family, thinking := modelalias.FamilyKey(remembered), modelalias.IsThinking(remembered)
	for raw := range valid {
		if raw == remembered || modelalias.FamilyKey(raw) != family || modelalias.IsThinking(raw) != thinking {
			continue
		}
		timing := p.Health.StartTiming(up, raw)
		if timing.Samples == 0 || !p.rawRouteReady(up, raw) {
			continue
		}
		if !measured || timing.Latency < bestTiming.Latency || timing.Latency == bestTiming.Latency && best != remembered && raw < best {
			best, bestTiming, measured = raw, timing, true
		}
	}
	return best
}
