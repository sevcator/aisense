package routehealth

import (
	"math"
	"time"

	"aisense/internal/config"
)

// Hitchance is a deterministic routing score, not a statistical guarantee.
func ResponseHitchance(d time.Duration) float64 {
	if d <= 0 {
		return 0
	}
	for _, band := range []struct {
		until time.Duration
		score float64
	}{
		{10 * time.Second, 100}, {15 * time.Second, 90}, {20 * time.Second, 85}, {25 * time.Second, 80},
		{30 * time.Second, 75}, {35 * time.Second, 70}, {40 * time.Second, 65}, {45 * time.Second, 60}, {50 * time.Second, 55}, {100 * time.Second, 50},
	} {
		if d <= band.until {
			return band.score
		}
	}
	return 20
}

type Hitchance struct {
	LastAttemptAt     time.Time `json:"last_attempt_at,omitempty"`
	Percent           *float64  `json:"percent"`
	AverageMS         *float64  `json:"average_ms"`
	Samples           int       `json:"samples"`
	SuccessfulSamples int       `json:"successful_samples,omitempty"`
	TotalKeys         int       `json:"total_keys"`
	ObservedKeys      int       `json:"observed_keys"`
	AliveKeys         int       `json:"alive_keys"`
	FailedKeys        int       `json:"failed_keys"`
	UnknownKeys       int       `json:"unknown_keys"`
	RestrictedKeys    int       `json:"restricted_keys,omitempty"`
	RecentMaxMS       float64   `json:"-"`
}

func restrictKeyScore(up *config.Upstream, available bool, model, fingerprint string, score Hitchance) Hitchance {
	blocked := !available
	for _, raw := range up.KeyBlockedModels[fingerprint] {
		blocked = blocked || raw == model
	}
	if blocked {
		zero := 0.0
		score.Percent, score.AliveKeys, score.RestrictedKeys = &zero, 0, 1
	}
	return score
}

func responseHistoryScore(h config.KeyResponseHistory, now time.Time) Hitchance {
	h = config.CleanKeyResponseHistory(h, now)
	out := Hitchance{TotalKeys: 1, UnknownKeys: 1}
	if len(h.Samples) == 0 {
		return out
	}
	out.ObservedKeys, out.UnknownKeys = 1, 0
	out.LastAttemptAt = h.Samples[len(h.Samples)-1].AttemptAt
	var sum float64
	for _, sample := range h.Samples {
		if sample.ResponseMS > 0 {
			sum += sample.ResponseMS
			out.Samples++
			if !sample.Failed {
				out.SuccessfulSamples++
			}
		}
	}
	if out.Samples > 0 {
		avg := sum / float64(out.Samples)
		out.AverageMS = &avg
	}
	for i, starts := len(h.Samples)-1, 0; i >= 0 && starts < 8; i-- {
		if h.Samples[i].ResponseMS > 0 {
			out.RecentMaxMS = max(out.RecentMaxMS, h.Samples[i].ResponseMS)
			starts++
		}
	}
	score := 0.0
	if last := h.Samples[len(h.Samples)-1]; last.ResponseMS > 0 && !last.Failed && out.AverageMS != nil {
		out.AliveKeys = 1
		score = ResponseHitchance(time.Duration(*out.AverageMS * float64(time.Millisecond)))
	} else {
		out.FailedKeys = 1
	}
	out.Percent = &score
	return out
}

func (m *Manager) KeyHitchance(up *config.Upstream, model, fingerprint string) Hitchance {
	if up == nil || !config.ValidKeyResponseCredential(up, fingerprint) {
		return Hitchance{}
	}
	available := up.ModelVisible(model)
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.ensure(up)
	return restrictKeyScore(up, available, model, fingerprint, responseHistoryScore(e.KeyResponses[model][fingerprint], m.now()))
}

func (m *Manager) KeyHitchances(up *config.Upstream, model string) map[string]Hitchance {
	out := map[string]Hitchance{}
	if up == nil {
		return out
	}
	available := up.ModelVisible(model)
	keys := config.KeyResponseCredentials(up)
	m.mu.Lock()
	defer m.mu.Unlock()
	e, now := m.ensure(up), m.now()
	for _, key := range keys {
		fingerprint := config.KeyFingerprint(key)
		out[fingerprint] = restrictKeyScore(up, available, model, fingerprint, responseHistoryScore(e.KeyResponses[model][fingerprint], now))
	}
	return out
}

func (m *Manager) RecordKeyResponse(up *config.Upstream, model, fingerprint string, attempted time.Time, response time.Duration) {
	m.recordKeyResponse(up, model, fingerprint, attempted, response, true)
}

// Rejected output never contributes a successful timing for the requested model.
func (m *Manager) RejectKeyResponse(up *config.Upstream, model, fingerprint string, attempted time.Time) {
	m.recordKeyResponse(up, model, fingerprint, attempted, 0, false)
}

func (m *Manager) recordKeyResponse(up *config.Upstream, model, fingerprint string, attempted time.Time, response time.Duration, keepStart bool) {
	if up == nil || model == "" || !config.ValidKeyResponseCredential(up, fingerprint) || response < 0 || response > 10*time.Minute {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	sample := config.KeyResponseSample{AttemptAt: attempted, ObservedAt: now, ResponseMS: float64(response) / float64(time.Millisecond), Failed: response == 0}
	if !config.ValidKeyResponseSample(sample, now) {
		return
	}
	e := m.ensure(up)
	if e.KeyResponses == nil {
		e.KeyResponses = config.KeyResponseModels{}
	}
	if e.KeyResponses[model] == nil {
		e.KeyResponses[model] = map[string]config.KeyResponseHistory{}
	}
	h := e.KeyResponses[model][fingerprint]
	replaced := false
	for i, previous := range h.Samples {
		if previous.AttemptAt.Equal(attempted) {
			if sample.Failed && keepStart && previous.ResponseMS > 0 {
				sample.ResponseMS = previous.ResponseMS
			}
			h.Samples[i] = sample
			replaced = true
			break
		}
	}
	if !replaced {
		h.Samples = append(h.Samples, sample)
	}
	e.KeyResponses[model][fingerprint] = config.CleanKeyResponseHistory(h, now)
	trimKeyResponses(e)
}

func trimKeyResponses(e *entry) {
	count := 0
	var oldestModel, oldestKey string
	var oldest time.Time
	for model, keys := range e.KeyResponses {
		for key, h := range keys {
			count++
			at := config.LatestKeyResponseObservation(h)
			if oldest.IsZero() || at.Before(oldest) {
				oldestModel, oldestKey, oldest = model, key, at
			}
		}
	}
	if count > config.MaxKeyResponseRoutes {
		delete(e.KeyResponses[oldestModel], oldestKey)
		if len(e.KeyResponses[oldestModel]) == 0 {
			delete(e.KeyResponses, oldestModel)
		}
	}
}

func (m *Manager) ModelHitchance(up *config.Upstream, model string) Hitchance {
	out := Hitchance{}
	if up == nil || up.AuthMode == "passthrough" {
		return out
	}
	available := up.ModelVisible(model)
	return m.modelHitchanceWithAvailability(up, model, available)
}

func (m *Manager) modelHitchanceWithAvailability(up *config.Upstream, model string, available bool) Hitchance {
	out := Hitchance{}
	if up == nil || up.AuthMode == "passthrough" {
		return out
	}
	keys := config.KeyResponseCredentials(up)
	m.mu.Lock()
	defer m.mu.Unlock()
	out.TotalKeys = len(keys)
	e, now := m.ensure(up), m.now()
	var scoreSum, averageSum float64
	for _, key := range keys {
		fingerprint := config.KeyFingerprint(key)
		s := restrictKeyScore(up, available, model, fingerprint, responseHistoryScore(e.KeyResponses[model][fingerprint], now))
		out.UnknownKeys += s.UnknownKeys
		out.RestrictedKeys += s.RestrictedKeys
		if s.Percent == nil {
			continue
		}
		out.ObservedKeys += s.ObservedKeys
		out.AliveKeys += s.AliveKeys
		out.FailedKeys += s.FailedKeys
		out.Samples += s.Samples
		scoreSum += *s.Percent
		if s.AliveKeys > 0 && s.AverageMS != nil {
			averageSum += *s.AverageMS
		}
	}
	if out.AliveKeys > 0 {
		avg := averageSum / float64(out.AliveKeys)
		out.AverageMS = &avg
	}
	if out.TotalKeys == 0 || !up.Enabled {
		score := 0.0
		out.Percent = &score
		out.AliveKeys = 0
	} else if out.ObservedKeys > 0 || out.RestrictedKeys > 0 {
		score := math.Round(scoreSum/float64(out.TotalKeys)*100) / 100
		out.Percent = &score
	}
	return out
}

func (m *Manager) ModelHitchances(up *config.Upstream) map[string]Hitchance {
	out := map[string]Hitchance{}
	if up == nil || up.AuthMode == "passthrough" {
		return out
	}
	m.mu.Lock()
	models := make([]string, 0, len(m.ensure(up).KeyResponses))
	for model := range m.ensure(up).KeyResponses {
		models = append(models, model)
	}
	m.mu.Unlock()
	for _, model := range models {
		available := up.ModelVisible(model)
		out[model] = m.modelHitchanceWithAvailability(up, model, available)
	}
	return out
}
