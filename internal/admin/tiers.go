package admin

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"aisense/internal/modelalias"
	"aisense/internal/pricing"
)

func validateTierSources(sources []string) ([]string, error) {
	cleaned := make([]string, 0, len(sources))
	seen := map[string]bool{}
	for _, raw := range sources {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if len(raw) > 2048 || strings.ContainsAny(raw, "\x00\r\n") {
			return nil, fmt.Errorf("invalid tier catalog source URL")
		}
		parsed, err := url.Parse(raw)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return nil, fmt.Errorf("tier catalog source %q must be an HTTP(S) URL", raw)
		}
		if parsed.User != nil {
			return nil, fmt.Errorf("tier catalog source URL must not contain credentials")
		}
		if !seen[raw] {
			seen[raw] = true
			cleaned = append(cleaned, raw)
		}
	}
	return cleaned, nil
}

func (s *Server) tierPools() (tierPool, freePool []string) {
	cfg := s.Cfg.Get()
	for _, up := range cfg.Upstreams {
		tierPool = append(tierPool, cfg.Models.TierModelNames(up)...)
		freePool = append(freePool, cfg.Models.FreeTierModelNames(up)...)
	}
	return tierPool, freePool
}

func (s *Server) tierRowsForScope(scope string) (rows []pricing.CatalogRow, ok bool) {
	tierPool, freePool := s.tierPools()
	rankRows := func(pool []string, tier string) []pricing.CatalogRow {
		if s.Pricing != nil {
			return s.Pricing.RankRows(pool, tier)
		}
		ranked := modelalias.RankTierCandidates(pool, tier)
		out := make([]pricing.CatalogRow, 0, len(ranked))
		for i, name := range ranked {
			p := pricing.PseudoPrice(modelalias.TierRank(name))
			isFree := tier == modelalias.TierFree || modelalias.IsFreeModelName(name)
			if isFree {
				p = 0
			}
			out = append(out, pricing.CatalogRow{
				Rank:    i + 1,
				Family:  modelalias.FamilyKey(name),
				Model:   name,
				Input:   p,
				Output:  p,
				Blended: p,
				Free:    isFree,
				Source:  "heuristic",
			})
		}
		return out
	}
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case "", "public":
		if s.Pricing != nil {
			return s.Pricing.PublicCatalog(), true
		}
		return []pricing.CatalogRow{}, true
	case "auto-best":
		return rankRows(tierPool, modelalias.TierBest), true
	case "auto-cheap":
		return rankRows(tierPool, modelalias.TierCheap), true
	case "free":
		return rankRows(freePool, modelalias.TierFree), true
	default:
		return nil, false
	}
}

func (s *Server) tierCatalog(w http.ResponseWriter, r *http.Request) {
	scope := strings.TrimSpace(r.URL.Query().Get("scope"))
	format := strings.TrimSpace(r.URL.Query().Get("format"))
	if format != "" {
		rows, ok := s.tierRowsForScope(scope)
		if !ok {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "scope must be public, auto-best, auto-cheap, or free"})
			return
		}
		body, contentType, ext, err := pricing.FormatCatalog(rows, format)
		if err != nil {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		w.Header().Set("Content-Type", contentType)
		if r.URL.Query().Get("download") == "1" {
			name := scope
			if name == "" {
				name = "public"
			}
			w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="aisense-tier-%s.%s"`, name, ext))
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
		return
	}

	cfg := s.Cfg.Get()
	var count int
	var fetched time.Time
	var sources []string
	var lastErr string
	if s.Pricing != nil {
		count, fetched, sources, lastErr = s.Pricing.Status()
	}
	publicRows, _ := s.tierRowsForScope("public")
	bestRows, _ := s.tierRowsForScope(modelalias.TierBest)
	cheapRows, _ := s.tierRowsForScope(modelalias.TierCheap)
	freeRows, _ := s.tierRowsForScope(modelalias.TierFree)

	effectiveSources := cfg.TierPricing.Sources
	if len(effectiveSources) == 0 {
		effectiveSources = pricing.DefaultSources()
	}
	statusObj := map[string]any{
		"count":             count,
		"sources":           sources,
		"effective_sources": effectiveSources,
		"last_error":        lastErr,
	}
	if !fetched.IsZero() {
		statusObj["fetched_at"] = fetched
	}

	s.writeJSON(w, http.StatusOK, map[string]any{
		"tier_pricing":      cfg.TierPricing,
		"default_sources":   pricing.DefaultSources(),
		"supported_formats": []string{"json", "litellm", "openrouter", "csv", "tsv", "markdown", "text"},
		"status":            statusObj,
		"public_catalog":    publicRows,
		"tiers": map[string]any{
			modelalias.TierBest:  bestRows,
			modelalias.TierCheap: cheapRows,
			modelalias.TierFree:  freeRows,
		},
	})
}

func (s *Server) refreshTierCatalog(w http.ResponseWriter, r *http.Request) {
	if s.Pricing == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "tier catalog manager is not configured"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	count, sources, err := s.Pricing.Refresh(ctx)
	if err != nil && count == 0 {
		s.writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	combosUpdated, _ := s.RefreshAutoCombos()
	resp := map[string]any{
		"ok":             true,
		"count":          count,
		"sources":        sources,
		"combos_updated": combosUpdated,
	}
	if err != nil {
		resp["warning"] = err.Error()
	}
	s.writeJSON(w, http.StatusOK, resp)
}
