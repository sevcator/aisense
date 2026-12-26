package routehealth

import (
	"aisense/internal/config"
	"time"
)

func (m *Manager) ModelTimings(up *config.Upstream) map[string]config.ModelPerformance {
	m.mu.Lock()
	defer m.mu.Unlock()
	if up == nil {
		return map[string]config.ModelPerformance{}
	}
	return timingsForEntry(m.ensure(up), m.now())
}

func (m *Manager) PerformanceSnapshot() map[string]config.UpstreamPerformance {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]config.UpstreamPerformance{}
	latest := map[string]time.Time{}
	for _, e := range m.entries {
		models := timingsForEntry(e, m.now())
		var observed time.Time
		for _, timing := range models {
			if timing.ObservedAt.After(observed) {
				observed = timing.ObservedAt
			}
		}
		for _, keys := range e.KeyResponses {
			for _, h := range keys {
				for _, sample := range h.Samples {
					if sample.ObservedAt.After(observed) {
						observed = sample.ObservedAt
					}
				}
			}
		}
		if (len(models) > 0 || len(e.KeyResponses) > 0) && observed.After(latest[e.ID]) {
			out[e.ID] = config.UpstreamPerformance{Identity: e.AuthIdentity, Models: models, Keys: config.CloneKeyResponses(e.KeyResponses)}
			latest[e.ID] = observed
		}
	}
	return out
}

// RecordPerformance measures first useful output (including thinking) separately
// from actionable text/tool output. Only the first measurement orders routes.
func (m *Manager) RecordPerformance(up *config.Upstream, model string, start, action time.Duration) {
	if up == nil || model == "" || start <= 0 || start > 5*time.Minute || action < 0 || action > 10*time.Minute || action > 0 && action < start {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.ensure(up)
	now := m.now()
	previous := e.Performance[model]
	p := config.ModelPerformance{StartMS: float64(start) / float64(time.Millisecond), ActionMS: float64(action) / float64(time.Millisecond), Samples: 1, ObservedAt: now}
	if t := timingFor(e, model, now); t.Samples > 0 {
		p.StartMS, p.Samples, p.RecentMaxMS = float64(t.Latency)/float64(time.Millisecond), t.Samples, float64(t.RecentMax)/float64(time.Millisecond)
		p.ObservedAt = t.ObservedAt
	}
	if p.ActionMS > 0 {
		if config.ValidModelPerformance(previous, now) && previous.ActionMS > 0 {
			p.ActionMS = latencyAlpha*p.ActionMS + (1-latencyAlpha)*previous.ActionMS
		}
		p.ActionMS = max(p.ActionMS, p.StartMS)
		p.ReasoningMS = p.ActionMS - p.StartMS
	}
	if e.Performance == nil {
		e.Performance = map[string]config.ModelPerformance{}
	}
	if _, found := e.Performance[model]; !found && len(e.Performance) >= config.MaxModelTimings {
		oldest := ""
		for key, value := range e.Performance {
			if oldest == "" || value.ObservedAt.Before(e.Performance[oldest].ObservedAt) {
				oldest = key
			}
		}
		delete(e.Performance, oldest)
	}
	e.Performance[model] = p
}

// First output remains visible and persistable while a stream is still active.
func timingsForEntry(e *entry, now time.Time) map[string]config.ModelPerformance {
	out := map[string]config.ModelPerformance{}
	for model, p := range e.Performance {
		if config.ValidModelPerformance(p, now) {
			out[model] = p
		}
	}
	for model := range e.Latency {
		t := timingFor(e, model, now)
		if t.Samples > 0 && t.ObservedAt.After(out[model].ObservedAt) {
			out[model] = config.ModelPerformance{StartMS: float64(t.Latency) / float64(time.Millisecond), Samples: t.Samples, ObservedAt: t.ObservedAt, RecentMaxMS: float64(t.RecentMax) / float64(time.Millisecond)}
		}
	}
	return out
}
