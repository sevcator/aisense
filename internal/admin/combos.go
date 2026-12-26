package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"time"

	"aisense/internal/config"
)

// upsertCombo saves one combo. The optional original name renames an existing
// combo; without it the name decides whether this creates or replaces one.
func (s *Server) upsertCombo(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name             string   `json:"name"`
		Models           []string `json:"models"`
		DisabledModels   []string `json:"disabled_models"`
		AutoRefreshTier  string   `json:"auto_refresh_tier"`
		AutoRefreshLimit int      `json:"auto_refresh_limit"`
		Original         string   `json:"original_name"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		s.writeJSON(w, 400, map[string]string{"error": "invalid combo"})
		return
	}
	tier := strings.ToLower(strings.TrimSpace(in.AutoRefreshTier))
	models := in.Models
	var refreshedAt time.Time
	if tier != "" && len(models) == 0 {
		if populated := s.autoComboModels(tier, in.AutoRefreshLimit); len(populated) > 0 {
			models = populated
			refreshedAt = time.Now()
		}
	}
	combo := &config.ModelCombo{
		Name:             strings.TrimSpace(in.Name),
		Models:           models,
		DisabledModels:   in.DisabledModels,
		AutoRefreshTier:  tier,
		AutoRefreshLimit: in.AutoRefreshLimit,
		LastRefreshedAt:  refreshedAt,
	}
	original := strings.TrimSpace(in.Original)
	if original == "" {
		original = combo.Name
	}
	err := s.Cfg.Update(func(c *config.Config) error {
		for i, existing := range c.Combos {
			if strings.EqualFold(strings.TrimSpace(existing.Name), original) {
				if combo.LastRefreshedAt.IsZero() && existing.AutoRefreshTier == combo.AutoRefreshTier {
					combo.LastRefreshedAt = existing.LastRefreshedAt
				}
				c.Combos[i] = combo
				return nil
			}
		}
		c.Combos = append(c.Combos, combo)
		return nil
	})
	if err != nil {
		s.writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	s.writeJSON(w, 200, map[string]string{"ok": "saved"})
}

// toggleComboModel enables or disables a single model inside an existing combo.
func (s *Server) toggleComboModel(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Combo   string `json:"combo"`
		Model   string `json:"model"`
		Enabled bool   `json:"enabled"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request"})
		return
	}
	comboName := strings.TrimSpace(in.Combo)
	modelName := strings.TrimSpace(in.Model)
	if comboName == "" || modelName == "" {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "combo and model are required"})
		return
	}
	foundCombo := false
	foundModel := false
	var updated *config.ModelCombo
	err := s.Cfg.Update(func(c *config.Config) error {
		for _, combo := range c.Combos {
			if !strings.EqualFold(strings.TrimSpace(combo.Name), comboName) {
				continue
			}
			foundCombo = true
			for _, m := range combo.Models {
				if strings.EqualFold(strings.TrimSpace(m), modelName) {
					foundModel = true
					modelName = m
					break
				}
			}
			if !foundModel {
				return nil
			}
			nextDisabled := make([]string, 0, len(combo.DisabledModels)+1)
			for _, d := range combo.DisabledModels {
				if !strings.EqualFold(strings.TrimSpace(d), modelName) {
					nextDisabled = append(nextDisabled, d)
				}
			}
			if !in.Enabled {
				nextDisabled = append(nextDisabled, modelName)
			}
			combo.DisabledModels = nextDisabled
			cp := *combo
			updated = &cp
			return nil
		}
		return nil
	})
	if err != nil {
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if !foundCombo {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "combo not found"})
		return
	}
	if !foundModel {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "model not found in combo"})
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "combo": updated})
}

func (s *Server) autoComboModels(tier string, limit int) []string {
	rows, ok := s.tierRowsForScope(tier)
	if !ok || len(rows) == 0 {
		return nil
	}
	capN := limit
	if capN <= 0 {
		capN = config.DefaultComboRefreshCap
	}
	if capN > len(rows) {
		capN = len(rows)
	}
	out := make([]string, 0, capN)
	for i := 0; i < capN; i++ {
		out = append(out, rows[i].Model)
	}
	return out
}

// RefreshAutoCombos updates every combo that has auto_refresh_tier configured
// using the latest benchmark/pricing catalog and enabled upstreams, while
// preserving each combo's disabled_models selections.
func (s *Server) RefreshAutoCombos() (int, error) {
	cfg := s.Cfg.Get()
	hasAuto := false
	for _, combo := range cfg.Combos {
		if combo != nil && strings.TrimSpace(combo.AutoRefreshTier) != "" {
			hasAuto = true
			break
		}
	}
	if !hasAuto {
		return 0, nil
	}
	// Precompute candidate lists per tier outside the config write lock.
	tierModels := map[string][]string{}
	for _, combo := range cfg.Combos {
		if combo == nil {
			continue
		}
		tier := strings.ToLower(strings.TrimSpace(combo.AutoRefreshTier))
		if tier == "" {
			continue
		}
		if _, exists := tierModels[tier]; !exists {
			rows, ok := s.tierRowsForScope(tier)
			if ok {
				list := make([]string, 0, len(rows))
				for _, r := range rows {
					list = append(list, r.Model)
				}
				tierModels[tier] = list
			}
		}
	}
	now := time.Now()
	updated := 0
	err := s.Cfg.Update(func(c *config.Config) error {
		for _, combo := range c.Combos {
			if combo == nil {
				continue
			}
			tier := strings.ToLower(strings.TrimSpace(combo.AutoRefreshTier))
			if tier == "" {
				continue
			}
			ranked := tierModels[tier]
			if len(ranked) == 0 {
				continue
			}
			capN := combo.AutoRefreshLimit
			if capN <= 0 {
				capN = config.DefaultComboRefreshCap
			}
			if capN > len(ranked) {
				capN = len(ranked)
			}
			next := append([]string(nil), ranked[:capN]...)
			if !reflect.DeepEqual(combo.Models, next) {
				combo.Models = next
				updated++
			}
			combo.LastRefreshedAt = now
		}
		return nil
	})
	return updated, err
}

func (s *Server) refreshCombos(w http.ResponseWriter, r *http.Request) {
	var in struct {
		RefreshCatalog bool `json:"refresh_catalog"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in)
	}
	var catalogWarning string
	if in.RefreshCatalog && s.Pricing != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
		defer cancel()
		if count, _, err := s.Pricing.Refresh(ctx); err != nil {
			if count == 0 {
				catalogWarning = err.Error()
			}
		}
	}
	updated, err := s.RefreshAutoCombos()
	if err != nil {
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	resp := map[string]any{
		"ok":      true,
		"updated": updated,
		"combos":  s.Cfg.Get().Combos,
	}
	if catalogWarning != "" {
		resp["warning"] = catalogWarning
	}
	s.writeJSON(w, http.StatusOK, resp)
}

func (s *Server) deleteCombo(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if name == "" {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name is required"})
		return
	}
	removed := false
	err := s.Cfg.Update(func(c *config.Config) error {
		out := c.Combos[:0]
		for _, combo := range c.Combos {
			if strings.EqualFold(strings.TrimSpace(combo.Name), name) {
				removed = true
				continue
			}
			out = append(out, combo)
		}
		c.Combos = out
		return nil
	})
	if err != nil {
		s.writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	if !removed {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "combo not found"})
		return
	}
	s.writeJSON(w, 200, map[string]string{"ok": "deleted"})
}
