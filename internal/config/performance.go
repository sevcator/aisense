package config

import (
	"errors"
	"math"
	"time"
)

const PerformanceTTL = 24 * time.Hour
const MaxModelTimings = 512

func ValidModelPerformance(p ModelPerformance, now time.Time) bool {
	if p.Samples < 1 || p.Samples > 1_000_000 || p.ObservedAt.IsZero() || p.ObservedAt.After(now) {
		return false
	}
	for _, v := range []float64{p.StartMS, p.ActionMS, p.ReasoningMS, p.RecentMaxMS} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 600_000 {
			return false
		}
	}
	return p.StartMS > 0 && p.StartMS <= 300_000 && p.RecentMaxMS <= 300_000 && (p.ActionMS == 0 && p.ReasoningMS == 0 || p.ActionMS >= p.StartMS && math.Abs(p.ActionMS-p.StartMS-p.ReasoningMS) < 1)
}

type UpstreamPerformance struct {
	Identity string
	Models   map[string]ModelPerformance
	Keys     KeyResponseModels
}

func (m *Manager) SavePerformance(snapshot map[string]UpstreamPerformance) error {
	if len(snapshot) == 0 {
		return nil
	}
	err := m.Update(func(c *Config) error {
		changed := false
		now := time.Now()
		for _, up := range c.Upstreams {
			item, ok := snapshot[up.ID]
			if !ok || item.Identity != up.RoutingIdentity() {
				continue
			}
			if up.Health == nil {
				up.Health = &UpstreamHealth{Identity: item.Identity}
			}
			if up.Health.Identity != item.Identity {
				continue
			}
			for model, timing := range item.Models {
				if model == "" || !up.ModelVisible(model) || !ValidModelPerformance(timing, now) {
					continue
				}
				previous, found := up.Health.ModelPerformance[model]
				if found && !timing.ObservedAt.After(previous.ObservedAt) {
					continue
				}
				if up.Health.ModelPerformance == nil {
					up.Health.ModelPerformance = map[string]ModelPerformance{}
				}
				if !found && len(up.Health.ModelPerformance) >= MaxModelTimings {
					oldest := ""
					for key, value := range up.Health.ModelPerformance {
						if oldest == "" || value.ObservedAt.Before(up.Health.ModelPerformance[oldest].ObservedAt) {
							oldest = key
						}
					}
					delete(up.Health.ModelPerformance, oldest)
				}
				up.Health.ModelPerformance[model] = timing
				changed = true
			}
			for model, keys := range PruneKeyResponses(up, item.Keys, now) {
				for fingerprint, history := range keys {
					previous := up.Health.KeyResponses[model][fingerprint]
					if len(previous.Samples) > 0 && !LatestKeyResponseObservation(history).After(LatestKeyResponseObservation(previous)) {
						continue
					}
					if up.Health.KeyResponses == nil {
						up.Health.KeyResponses = KeyResponseModels{}
					}
					if up.Health.KeyResponses[model] == nil {
						up.Health.KeyResponses[model] = map[string]KeyResponseHistory{}
					}
					up.Health.KeyResponses[model][fingerprint] = history
					changed = true
				}
			}
		}
		if !changed {
			return errUpstreamHealthUnchanged
		}
		return nil
	})
	if errors.Is(err, errUpstreamHealthUnchanged) {
		return nil
	}
	return err
}
