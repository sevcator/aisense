package config

import (
	"errors"
	"math"
	"strings"
	"time"

	"aisense/internal/modelalias"
)

// CachedRoute is one successful upstream/credential/raw-model combination.
// Identity prevents a route from surviving an endpoint or auth-context edit.
type CachedRoute struct {
	Type           string            `json:"type"`
	Model          string            `json:"model"`
	UpstreamModel  string            `json:"upstream_model,omitempty"`
	UpstreamID     string            `json:"upstream_id"`
	Identity       string            `json:"identity"`
	KeyFingerprint string            `json:"key_fingerprint,omitempty"`
	CachedAt       time.Time         `json:"cached_at"`
	StartTiming    *RouteStartTiming `json:"start_timing,omitempty"`
}

// Only metadata is persisted: never request/answer content or credentials.
type RouteStartTiming struct {
	LatencyMS   float64   `json:"latency_ms"`
	Samples     int       `json:"samples"`
	ObservedAt  time.Time `json:"observed_at"`
	RecentMaxMS float64   `json:"recent_max_ms,omitempty"`
}

func validStartTiming(timing *RouteStartTiming, now time.Time) bool {
	return timing != nil && !math.IsNaN(timing.LatencyMS) && !math.IsInf(timing.LatencyMS, 0) && timing.LatencyMS > 0 && timing.LatencyMS <= 300_000 && !math.IsNaN(timing.RecentMaxMS) && !math.IsInf(timing.RecentMaxMS, 0) && timing.RecentMaxMS >= 0 && timing.RecentMaxMS <= 300_000 && timing.Samples > 0 && timing.Samples <= 1_000_000 && !timing.ObservedAt.IsZero() && !timing.ObservedAt.After(now)
}

var errCachedRoutesUnchanged = errors.New("cached routes unchanged")

func (r CachedRoute) CacheKey() string {
	return strings.Join([]string{r.Type, modelalias.FamilyKey(r.Model), r.UpstreamID, r.KeyFingerprint, r.UpstreamModel}, "\x00")
}

func CachedCredentialPresent(up *Upstream, fingerprint string) bool {
	if fingerprint == "" { // legacy cache records
		return true
	}
	keys := NormalizeAPIKeys(up.APIKeys)
	if up.AuthMode == "none" || up.AuthMode == "oauth" || up.AuthMode == "passthrough" || len(keys) == 0 {
		keys = []string{""}
	}
	for _, key := range keys {
		if KeyFingerprint(key) == fingerprint {
			return true
		}
	}
	return false
}

func normalizeCachedRoutes(c *Config) {
	if len(c.CachedRoutes) == 0 {
		return
	}
	live := make(map[string]*Upstream, len(c.Upstreams))
	for _, up := range c.Upstreams {
		if up != nil && up.Enabled {
			live[up.ID] = up
		}
	}
	now := time.Now()
	out := make([]CachedRoute, 0, len(c.CachedRoutes))
	indices := map[string]int{}
	for _, route := range c.CachedRoutes {
		route.Model = modelalias.CleanAliasLabel(route.Model, route.UpstreamModel)
		if !validStartTiming(route.StartTiming, now) {
			route.StartTiming = nil
		}
		up := live[route.UpstreamID]
		if up == nil || route.Identity != up.RoutingIdentity() || !up.ModelVisible(route.Model) || !CachedCredentialPresent(up, route.KeyFingerprint) {
			continue
		}
		key := route.CacheKey()
		if i, exists := indices[key]; exists {
			if route.CachedAt.After(out[i].CachedAt) {
				out[i] = route
			}
			continue
		}
		indices[key] = len(out)
		out = append(out, route)
	}
	c.CachedRoutes = out
}

// RecordCachedRoute persists distinct working upstreams for a model. Every
// validated response refreshes its timestamp; success evidence never ages out.
func (m *Manager) RecordCachedRoute(snapshot *Upstream, typ, model, keyFingerprint string, timings ...*RouteStartTiming) error {
	return m.RecordCachedModelRoute(snapshot, typ, model, "", keyFingerprint, timings...)
}

func (m *Manager) RecordCachedModelRoute(snapshot *Upstream, typ, model, rawModel, keyFingerprint string, timings ...*RouteStartTiming) error {
	if snapshot == nil || typ == "" || model == "" {
		return nil
	}
	err := m.Update(func(c *Config) error {
		current := map[string]*Upstream{}
		for _, up := range c.Upstreams {
			if up != nil && up.Enabled {
				current[up.ID] = up
			}
		}
		up := current[snapshot.ID]
		if up == nil || up.RoutingIdentity() != snapshot.RoutingIdentity() || !up.ModelVisible(model) || !CachedCredentialPresent(up, keyFingerprint) || rawModel != "" && !up.ModelVisible(rawModel) {
			return errCachedRoutesUnchanged
		}
		now := time.Now()
		for _, route := range c.CachedRoutes {
			if route.UpstreamID == up.ID && route.Type == typ && modelalias.FamilyKey(route.Model) == modelalias.FamilyKey(model) && !now.After(route.CachedAt) {
				now = route.CachedAt.Add(time.Nanosecond)
			}
		}
		var timing *RouteStartTiming
		if len(timings) > 0 && validStartTiming(timings[0], now) {
			copy := *timings[0]
			timing = &copy
		}
		changed, found := false, false
		routes := make([]CachedRoute, 0, len(c.CachedRoutes)+1)
		for _, route := range c.CachedRoutes {
			owner := current[route.UpstreamID]
			if owner == nil || route.Identity != owner.RoutingIdentity() || !owner.ModelVisible(route.Model) {
				changed = true
				continue
			}
			if route.UpstreamID == up.ID && route.Type == typ && modelalias.FamilyKey(route.Model) == modelalias.FamilyKey(model) && route.KeyFingerprint == keyFingerprint && (route.UpstreamModel == rawModel || route.UpstreamModel == "") {
				found = true
				route.CachedAt = now
				route.Model = model
				route.KeyFingerprint = keyFingerprint
				route.UpstreamModel = rawModel
				if timing != nil {
					route.StartTiming = timing
				}
				changed = true
			}
			routes = append(routes, route)
		}
		if !found {
			routes = append(routes, CachedRoute{Type: typ, Model: model, UpstreamModel: rawModel, UpstreamID: up.ID, Identity: up.RoutingIdentity(), KeyFingerprint: keyFingerprint, CachedAt: now, StartTiming: timing})
			changed = true
		}
		if !changed {
			return errCachedRoutesUnchanged
		}
		c.CachedRoutes = routes
		return nil
	})
	if errors.Is(err, errCachedRoutesUnchanged) {
		return nil
	}
	return err
}

// ForgetCachedRoute removes disproved success evidence, not a temporarily
// cooling route. A delayed failure cannot erase a newer success or a route
// whose endpoint/auth identity was edited while the request was in flight.
func (m *Manager) ForgetCachedRoute(snapshot *Upstream, typ, model string, before time.Time, fingerprints ...string) error {
	if snapshot == nil || typ == "" || model == "" {
		return nil
	}
	err := m.Update(func(c *Config) error {
		kept := make([]CachedRoute, 0, len(c.CachedRoutes))
		for _, route := range c.CachedRoutes {
			if len(fingerprints) > 0 && (route.KeyFingerprint != fingerprints[0] || route.UpstreamModel != "" && route.UpstreamModel != model) {
				kept = append(kept, route)
				continue
			}
			if route.UpstreamID == snapshot.ID && route.Identity == snapshot.RoutingIdentity() && route.Type == typ &&
				modelalias.FamilyKey(route.Model) == modelalias.FamilyKey(model) && !route.CachedAt.After(before) {
				continue
			}
			kept = append(kept, route)
		}
		if len(kept) == len(c.CachedRoutes) {
			return errCachedRoutesUnchanged
		}
		c.CachedRoutes = kept
		return nil
	})
	if errors.Is(err, errCachedRoutesUnchanged) {
		return nil
	}
	return err
}
