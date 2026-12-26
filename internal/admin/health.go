package admin

import (
	"aisense/internal/config"
	"aisense/internal/modelalias"
	"aisense/internal/routehealth"
	"encoding/json"
	"net/http"
	"time"
)

type upstreamHealthRecord struct {
	routehealth.Record
	KeyCount       int                                `json:"key_count"`
	Keys           []upstreamKeyHealth                `json:"keys,omitempty"`
	ModelTimings   map[string]config.ModelPerformance `json:"model_timings,omitempty"`
	ModelHitchance map[string]routehealth.Hitchance   `json:"model_hitchance,omitempty"`
}
type upstreamKeyHealth struct {
	Index          int                              `json:"index"`
	BlockedModels  int                              `json:"blocked_models,omitempty"`
	CooldownUntil  *time.Time                       `json:"cooldown_until,omitempty"`
	ModelHitchance map[string]routehealth.Hitchance `json:"model_hitchance,omitempty"`
}

type cachedRouteView struct {
	CachedRouteEntry
	Hitchance routehealth.Hitchance `json:"hitchance"`
}

func (s *Server) resetUpstreamHealth(w http.ResponseWriter, r *http.Request) {
	var in struct {
		UpstreamID string `json:"upstream_id"`
	}
	if json.NewDecoder(r.Body).Decode(&in) != nil || in.UpstreamID == "" {
		s.writeJSON(w, 400, map[string]string{"error": "upstream_id is required"})
		return
	}
	var snapshot *config.Upstream
	for _, up := range s.Cfg.Get().Upstreams {
		if up.ID == in.UpstreamID {
			snapshot = up
			break
		}
	}
	if snapshot == nil {
		s.writeJSON(w, 404, map[string]string{"error": "upstream not found"})
		return
	}
	s.healthManager().Reset(snapshot)
	if reset, ok := s.Proxy.(interface{ ResetUpstreamKeys(*config.Upstream) }); ok {
		reset.ResetUpstreamKeys(snapshot)
	}
	s.writeJSON(w, 200, map[string]bool{"ok": true})
}

func healthModelRoutes(up *config.Upstream) (map[string]bool, bool, bool) {
	routes := map[string]bool{}
	blocked := map[string]bool{}
	for _, model := range up.BlockedModels {
		if model == "*" {
			return routes, false, true
		}
		if family := modelalias.FamilyKey(model); family != "" {
			blocked[family] = true
		}
	}
	wildcard, restricted := false, false
	for _, model := range up.Models {
		if model == "*" {
			wildcard = true
			continue
		}
		if len(blocked) > 0 && blocked[modelalias.FamilyKey(model)] {
			restricted = true
			continue
		}
		rawRoutes := up.ModelAliases[model]
		if len(rawRoutes) == 0 {
			rawRoutes = []string{model}
		}
		for _, raw := range rawRoutes {
			if len(blocked) == 0 || !blocked[modelalias.FamilyKey(raw)] {
				routes[raw] = true
			} else {
				restricted = true
			}
		}
	}
	return routes, wildcard, restricted || wildcard && len(blocked) > 0
}

func (s *Server) upstreamHealth() []upstreamHealthRecord {
	cfg := s.Cfg.Get()
	records := s.healthManager().Snapshot(cfg.Upstreams)
	out := make([]upstreamHealthRecord, 0, len(records))
	for i, record := range records {
		up := cfg.Upstreams[i]
		keys := config.NormalizeAPIKeys(up.APIKeys)
		rec := upstreamHealthRecord{Record: record, KeyCount: len(keys), ModelTimings: s.healthManager().ModelTimings(up), ModelHitchance: s.healthManager().ModelHitchances(up)}
		keyChances := map[string]map[string]routehealth.Hitchance{}
		for model := range rec.ModelHitchance {
			keyChances[model] = s.healthManager().KeyHitchances(up, model)
		}
		swap := up.AuthMode == "" || up.AuthMode == "swap"
		if !up.Enabled {
			out = append(out, rec)
			continue
		}
		if swap && len(keys) == 0 {
			rec.Status, rec.StatusReason = "unavailable", "No usable API keys are configured for swap authentication."
			out = append(out, rec)
			continue
		}
		routes, wildcard, restricted := healthModelRoutes(up)
		if len(routes) == 0 && !wildcard {
			rec.Status, rec.StatusReason = "unavailable", "No usable model routes are configured."
			out = append(out, rec)
			continue
		}
		if !swap {
			keys = []string{""}
		}
		cooldowns := map[int]time.Time{}
		if runtime, ok := s.Proxy.(interface {
			UpstreamKeyCooldowns(*config.Upstream) map[int]time.Time
		}); ok {
			cooldowns = runtime.UpstreamKeyCooldowns(up)
		}
		usable := 0
		for i, key := range keys {
			blocked := 0
			for _, raw := range up.KeyBlockedModels[config.KeyFingerprint(key)] {
				if routes[raw] || wildcard {
					blocked++
				}
			}
			if swap {
				keyHealth := upstreamKeyHealth{Index: i, BlockedModels: blocked}
				keyHealth.ModelHitchance = map[string]routehealth.Hitchance{}
				for model, values := range keyChances {
					if h := values[config.KeyFingerprint(key)]; h.Percent != nil {
						keyHealth.ModelHitchance[model] = h
					}
				}
				if until := cooldowns[i]; until.After(time.Now()) {
					keyHealth.CooldownUntil = &until
				}
				rec.Keys = append(rec.Keys, keyHealth)
			}
			cooling := cooldowns[i].After(time.Now())
			if blocked > 0 || cooling {
				restricted = true
			}
			if !cooling && (wildcard || blocked < len(routes)) {
				usable++
			}
		}
		if usable == 0 {
			rec.Status, rec.StatusReason = "unavailable", "All configured model routes are restricted."
		} else if restricted && rec.Status != "unavailable" {
			rec.Status, rec.StatusReason = "degraded", "Some credentials or model routes are restricted."
		}
		out = append(out, rec)
	}
	return out
}
