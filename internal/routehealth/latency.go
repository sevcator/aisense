package routehealth

import (
	"aisense/internal/config"
	"math"
	"time"
)

const latencyAlpha = 0.3
const StartTimingTTL = config.PerformanceTTL

type latency struct {
	startEWMA   float64
	startCount  int
	startAt     time.Time
	startWindow [8]startSample
	startNext   int
}
type startSample struct {
	latency time.Duration
	at      time.Time
}
type StartTiming struct {
	Latency    time.Duration
	Samples    int
	ObservedAt time.Time
	RecentMax  time.Duration
}

func timingFor(e *entry, model string, now time.Time) StartTiming {
	if e == nil {
		return StartTiming{}
	}
	l := e.Latency[model]
	if l == nil || l.startCount == 0 || now.Before(l.startAt) {
		if p := e.Performance[model]; config.ValidModelPerformance(p, now) {
			return StartTiming{Latency: time.Duration(p.StartMS * float64(time.Millisecond)), Samples: p.Samples, ObservedAt: p.ObservedAt, RecentMax: time.Duration(p.RecentMaxMS * float64(time.Millisecond))}
		}
		return StartTiming{}
	}
	var recentMax time.Duration
	for _, sample := range l.startWindow {
		if !sample.at.IsZero() && !sample.at.After(now) {
			recentMax = max(recentMax, sample.latency)
		}
	}
	return StartTiming{Latency: time.Duration(l.startEWMA * float64(time.Millisecond)), Samples: l.startCount, ObservedAt: l.startAt, RecentMax: recentMax}
}

func (m *Manager) StartTiming(up *config.Upstream, model string) StartTiming {
	if up == nil || model == "" {
		return StartTiming{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return timingFor(m.ensure(up), model, m.now())
}

func (m *Manager) RestoreStartTiming(up *config.Upstream, model string, t StartTiming) {
	if up == nil || model == "" || t.Latency <= 0 || t.Latency > 5*time.Minute || t.Samples < 1 || t.Samples > 1_000_000 || t.RecentMax < 0 || t.RecentMax > 5*time.Minute {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if t.ObservedAt.IsZero() || t.ObservedAt.After(now) {
		return
	}
	e := m.ensure(up)
	if old := timingFor(e, model, now); !old.ObservedAt.IsZero() && !t.ObservedAt.After(old.ObservedAt) {
		return
	}
	if e.Latency == nil {
		e.Latency = map[string]*latency{}
	}
	e.Latency[model] = &latency{startEWMA: float64(t.Latency) / float64(time.Millisecond), startCount: t.Samples, startAt: t.ObservedAt,
		startWindow: [8]startSample{{latency: max(t.Latency, t.RecentMax), at: t.ObservedAt}}, startNext: 1}
}

func (m *Manager) RecordLatency(up *config.Upstream, model string, d time.Duration) {
	if up == nil || model == "" || d <= 0 || d > 5*time.Minute {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	e := m.ensure(up)
	if e.Latency == nil {
		e.Latency = map[string]*latency{}
	}
	l := e.Latency[model]
	if l == nil {
		if len(e.Latency) >= config.MaxModelTimings {
			oldest := ""
			for key, value := range e.Latency {
				if oldest == "" || value.startAt.Before(e.Latency[oldest].startAt) {
					oldest = key
				}
			}
			delete(e.Latency, oldest)
		}
		l = &latency{}
		e.Latency[model] = l
		if p := e.Performance[model]; config.ValidModelPerformance(p, now) {
			l.startEWMA, l.startCount, l.startAt = p.StartMS, p.Samples, p.ObservedAt
			l.startWindow[0] = startSample{latency: time.Duration(max(p.StartMS, p.RecentMaxMS) * float64(time.Millisecond)), at: p.ObservedAt}
			l.startNext = 1
		}
	}
	ms := float64(d) / float64(time.Millisecond)
	if l.startCount == 0 || now.Before(l.startAt) {
		l.startEWMA, l.startCount = ms, 0
		l.startWindow, l.startNext = [8]startSample{}, 0
	} else {
		l.startEWMA = latencyAlpha*ms + (1-latencyAlpha)*l.startEWMA
	}
	l.startCount = min(l.startCount+1, 1_000_000)
	l.startAt = now
	l.startWindow[l.startNext] = startSample{latency: d, at: now}
	l.startNext = (l.startNext + 1) % len(l.startWindow)
}

func latencyScore(e *entry, model string, now time.Time) int {
	t := timingFor(e, model, now)
	if t.Samples == 0 {
		return math.MaxInt
	}
	return int(math.Ceil(float64(t.Latency) / float64(time.Millisecond)))
}

// LatencyMs summarizes fresh measurements for display only. Routing uses each
// exact upstream model's own time and never averages across models.
func (m *Manager) LatencyMs(up *config.Upstream) float64 {
	if up == nil {
		return -1
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.ensure(up)
	now := m.now()
	seen := map[string]bool{}
	for model := range e.Latency {
		seen[model] = true
	}
	for model := range e.Performance {
		seen[model] = true
	}
	sum, n := 0.0, 0
	for model := range seen {
		if t := timingFor(e, model, now); t.Samples > 0 {
			sum += float64(t.Latency) / float64(time.Millisecond)
			n++
		}
	}
	if n == 0 {
		return -1
	}
	return sum / float64(n)
}
