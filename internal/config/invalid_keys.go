package config

import "errors"

var errInvalidKeyUnchanged = errors.New("invalid key cleanup unchanged")

// RemoveInvalidUpstreamKey changes only the rejected key on the same endpoint
// and auth context. Other credentials, including concurrently added ones, stay.
func (m *Manager) RemoveInvalidUpstreamKey(snapshot *Upstream, key string) (bool, error) {
	if snapshot == nil || key == "" || snapshot.AuthMode != "" && snapshot.AuthMode != "swap" {
		return false, nil
	}
	wasPresent := false
	for _, candidate := range snapshot.APIKeys {
		wasPresent = wasPresent || candidate == key
	}
	if !wasPresent || !m.Get().Routing.RemoveInvalidKeys {
		return false, nil
	}
	removed := false
	err := m.Update(func(c *Config) error {
		if !c.Routing.RemoveInvalidKeys {
			return errInvalidKeyUnchanged
		}
		for _, up := range c.Upstreams {
			if up.ID != snapshot.ID || !up.Enabled || up.RoutingIdentity() != snapshot.RoutingIdentity() {
				continue
			}
			keys := make([]string, 0, len(up.APIKeys))
			for _, candidate := range up.APIKeys {
				if candidate == key {
					removed = true
				} else {
					keys = append(keys, candidate)
				}
			}
			if !removed {
				return errInvalidKeyUnchanged
			}
			up.APIKeys = keys
			delete(up.KeyBlockedModels, KeyFingerprint(key))
			if len(keys) == 0 {
				// Never turn an exhausted swap pool into client-auth passthrough.
				up.Enabled = false
			}
			kept := make([]CachedRoute, 0, len(c.CachedRoutes))
			for _, route := range c.CachedRoutes {
				if route.UpstreamID == up.ID && (route.KeyFingerprint == "" || route.KeyFingerprint == KeyFingerprint(key)) {
					continue
				}
				kept = append(kept, route)
			}
			c.CachedRoutes = kept
			return nil
		}
		return errInvalidKeyUnchanged
	})
	if errors.Is(err, errInvalidKeyUnchanged) {
		return false, nil
	}
	return removed && err == nil, err
}
