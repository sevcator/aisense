package admin

import (
	"sort"

	"aisense/internal/config"
	"aisense/internal/modelalias"
)

// Match tier membership first, then recheck the actual advertised routes just
// like tier forwarding. A remote-only model or a wildcard is not a tier route.
func tierTestModelRoutes(policy config.ModelsCfg, up *config.Upstream) map[string]bool {
	families := map[string]bool{}
	for _, name := range policy.TierModelNames(up) {
		families[modelalias.FamilyKey(name)] = true
	}
	allowed := map[string]bool{}
	for _, name := range up.Models {
		if !families[modelalias.FamilyKey(name)] {
			continue
		}
		routes := up.ModelAliases[name]
		if len(routes) == 0 {
			routes = []string{name}
		}
		for _, raw := range routes {
			eligible, _ := policy.AgentTierDecision(raw)
			if !eligible || !up.AllowedByWhitelist(raw) || !up.ModelKeyAvailable(raw) {
				continue
			}
			blocked := false
			for _, pattern := range up.BlockedModels {
				if pattern == "*" || modelalias.Matches(pattern, raw) {
					blocked = true
					break
				}
			}
			if !blocked {
				allowed[raw] = true
			}
		}
	}
	return allowed
}

func (s *Server) selectTestModels(rawModels []string, up *config.Upstream, limit int, families []string) ([]string, []string) {
	available := map[string]bool{}
	for _, raw := range rawModels {
		available[raw] = true
	}
	inputs := append([]string(nil), rawModels...)
	aliases := map[string][]string{}
	for canonical, routes := range up.ModelAliases {
		for _, raw := range routes {
			if available[raw] {
				aliases[canonical] = append(aliases[canonical], raw)
			}
		}
		if len(aliases[canonical]) > 0 {
			// Build's explicit alias ownership needs its canonical input as well.
			// Only advertised raw routes are admitted, never synthesized aliases.
			inputs = append(inputs, canonical)
		}
	}
	catalog := modelalias.Build(inputs, aliases)
	if families == nil {
		eligible := []string{}
		for _, name := range catalog.Models {
			if modelalias.SelectableModel(name) && !modelalias.IsTierName(name) && !nonChatModel(name) {
				eligible = append(eligible, name)
			}
		}
		families = modelalias.TierCandidates(eligible, modelalias.TierBest)
		if s.Pricing != nil {
			if count, _, _, _ := s.Pricing.Status(); count > 0 {
				families = s.Pricing.TierCandidates(eligible, modelalias.TierBest)
			}
		}
		families = families[:min(limit, len(families))]
	}
	selected := []string{}
	for _, family := range families {
		name, ok := modelalias.Canonical(catalog.Models, family)
		if !ok {
			continue
		}
		routes := append([]string(nil), catalog.Aliases[name]...)
		if len(routes) == 0 {
			routes = []string{name}
		}
		sort.Slice(routes, func(i, j int) bool {
			if (routes[i] == name) != (routes[j] == name) {
				return routes[i] == name
			}
			return routes[i] < routes[j]
		})
		for _, raw := range routes {
			if available[raw] && raw != "*" && !modelalias.IsMetaName(raw) && modelalias.IsChatModel(raw) && !nonChatModel(raw) {
				selected = append(selected, raw)
				break
			}
		}
	}
	return selected, families
}
