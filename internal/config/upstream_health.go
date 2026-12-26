package config

import (
	"errors"
	"time"
)

// UpstreamHealth stores observed inference outcomes, not guessed availability.
// Current eligibility is derived from enabled state and live restrictions.
// Identity is an endpoint/auth-context fingerprint; no credentials are stored.
type UpstreamHealth struct {
	Identity         string                      `json:"identity"`
	Status           string                      `json:"status"`
	LastSuccessAt    *time.Time                  `json:"last_success_at,omitempty"`
	LastFailureAt    *time.Time                  `json:"last_failure_at,omitempty"`
	ModelPerformance map[string]ModelPerformance `json:"model_performance,omitempty"`
	KeyResponses     KeyResponseModels           `json:"key_responses,omitempty"`
}

// Timing metadata only; no prompts, reasoning text, credentials or tool data.
type ModelPerformance struct {
	StartMS     float64   `json:"start_ms"`
	RecentMaxMS float64   `json:"recent_max_ms,omitempty"`
	ActionMS    float64   `json:"action_ms"`
	ReasoningMS float64   `json:"reasoning_ms"`
	Samples     int       `json:"samples"`
	ObservedAt  time.Time `json:"observed_at"`
}

func cloneModelPerformance(in map[string]ModelPerformance) map[string]ModelPerformance {
	if in == nil {
		return nil
	}
	out := make(map[string]ModelPerformance, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

var errUpstreamHealthUnchanged = errors.New("upstream health unchanged")

// ObserveUpstreamHealth persists real inference evidence independently of the
// failure policy. Late successes cannot override a concurrently recorded failure.
func (m *Manager) ObserveUpstreamHealth(snapshot *Upstream, success bool) error {
	if snapshot == nil {
		return nil
	}
	err := m.Update(func(c *Config) error {
		for _, up := range c.Upstreams {
			if up.ID != snapshot.ID || !up.Enabled || up.RoutingIdentity() != snapshot.RoutingIdentity() {
				continue
			}
			now := time.Now()
			var next UpstreamHealth
			if up.Health != nil && up.Health.Identity == up.RoutingIdentity() {
				next = *up.Health
			}
			for _, previous := range []*time.Time{next.LastSuccessAt, next.LastFailureAt} {
				if previous != nil && !now.After(*previous) {
					now = previous.Add(time.Nanosecond)
				}
			}
			if success {
				if next.LastFailureAt != nil && (snapshot.Health == nil || snapshot.Health.Identity != next.Identity || snapshot.Health.LastFailureAt == nil || next.LastFailureAt.After(*snapshot.Health.LastFailureAt)) {
					return errUpstreamHealthUnchanged
				}
				next.Status = "available"
				next.LastSuccessAt = &now
			} else {
				next.Status = "unavailable"
				next.LastFailureAt = &now
			}
			next.Identity = up.RoutingIdentity()
			up.Health = &next
			return nil
		}
		return errUpstreamHealthUnchanged
	})
	if errors.Is(err, errUpstreamHealthUnchanged) {
		return nil
	}
	return err
}
