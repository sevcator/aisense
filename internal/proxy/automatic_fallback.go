package proxy

import (
	"net/http"

	"aisense/internal/config"
	"aisense/internal/modelalias"
)

// The explicitly requested chat family need not qualify as an agent-tier
// candidate. Only alternatives must pass best's admission rules. Preserve the
// requested family's advertised routes and tool handling without admitting it
// into other requests' fallback pools.
type automaticPreferenceKey struct{}

func automaticPreferredModel(r *http.Request, model string) bool {
	family, _ := r.Context().Value(automaticPreferenceKey{}).(string)
	return family != "" && family == modelalias.FamilyKey(model) && modelalias.SelectableModel(model)
}

// Keep the named family first within each cache stage. A live cached alternative
// gets a turn before speculative providers of a failed name.
func (p *Proxy) automaticModelWalk(model string, key *config.APIKey) []string {
	cfg := p.Cfg.Get()
	if !cfg.Models.AutomaticFallback || modelalias.IsTierName(model) || len(cfg.ComboModels(model)) > 0 || !allowedModel(key, model) {
		return nil
	}
	if !modelalias.SelectableModel(model) {
		return nil
	}
	out := []string{model}
	family := modelalias.FamilyKey(model)
	for _, next := range p.tierWalk(modelalias.TierBest, key) {
		if modelalias.FamilyKey(next) != family {
			out = append(out, next)
		}
	}
	if len(out) == 1 {
		return nil
	}
	return out
}
