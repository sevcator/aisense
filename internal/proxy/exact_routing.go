package proxy

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"aisense/internal/modelalias"
)

type exactModelKey struct{}

func exactRequestedModel(r *http.Request) string {
	model, _ := r.Context().Value(exactModelKey{}).(string)
	return model
}

// Routing controls belong to this gateway, never to the provider. Automatic
// remains governed by the operator's opt-in policy; exact overrides it for one
// request, without changing other clients or persisted settings.
func withExactRouting(r *http.Request, model string, composite bool) (*http.Request, error) {
	if len(r.Header.Values("X-Aisense-Routing")) > 1 {
		return nil, fmt.Errorf("X-Aisense-Routing must be specified once")
	}
	mode := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Aisense-Routing")))
	switch mode {
	case "", "automatic":
		return r, nil
	case "exact":
		if modelalias.IsTierName(model) || composite {
			return nil, fmt.Errorf("exact routing requires a named model, not a tier or combo")
		}
		return r.WithContext(context.WithValue(r.Context(), exactModelKey{}, model)), nil
	default:
		return nil, fmt.Errorf("X-Aisense-Routing must be exact or automatic")
	}
}

// Family identity ignores provider prefixes, case and punctuation. It keeps
// model versions/editions distinct and excludes speculative fuzzy matches,
// alternate generations and aliases pointing at another model family.
func exactModelRoute(requested, route string) bool {
	family := modelalias.FamilyKey(requested)
	return family != "" && family == modelalias.FamilyKey(route)
}
