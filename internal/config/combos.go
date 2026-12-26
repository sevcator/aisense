package config

import (
	"fmt"
	"strings"
	"time"

	"aisense/internal/modelalias"
)

// ModelCombo is a model name the user invents. A request for the combo walks
// its enabled models in order and answers with the first one an upstream can
// serve, so the next model takes over as soon as one becomes unavailable.
type ModelCombo struct {
	Name           string   `json:"name"`
	Models         []string `json:"models"`
	DisabledModels []string `json:"disabled_models,omitempty"`
	// AutoRefreshTier optionally links this combo to a built-in auto-model
	// tier ("auto-best", "auto-cheap", or "free") so its model list is
	// periodically refreshed when updated benchmark/pricing data arrives.
	AutoRefreshTier  string    `json:"auto_refresh_tier,omitempty"`
	AutoRefreshLimit int       `json:"auto_refresh_limit,omitempty"`
	LastRefreshedAt  time.Time `json:"last_refreshed_at,omitempty"`
}

const (
	maxCombos               = 64
	maxComboModels          = 256
	maxComboName            = 80
	DefaultComboRefreshCap  = 25
)

func cloneCombos(combos []*ModelCombo) []*ModelCombo {
	if combos == nil {
		return nil
	}
	out := make([]*ModelCombo, 0, len(combos))
	for _, combo := range combos {
		if combo == nil {
			continue
		}
		copied := *combo
		copied.Models = append([]string(nil), combo.Models...)
		copied.DisabledModels = append([]string(nil), combo.DisabledModels...)
		out = append(out, &copied)
	}
	return out
}

// NormalizeCombos trims every name and model list and drops empty entries and
// duplicate models, keeping the order the user gave them.
func NormalizeCombos(combos []*ModelCombo) []*ModelCombo {
	out := combos[:0]
	for _, combo := range combos {
		if combo == nil {
			continue
		}
		combo.Name = strings.TrimSpace(combo.Name)
		combo.Models = normalizeComboModels(combo.Models)
		combo.DisabledModels = normalizeComboModels(combo.DisabledModels)
		combo.AutoRefreshTier = strings.ToLower(strings.TrimSpace(combo.AutoRefreshTier))
		if combo.AutoRefreshLimit < 0 {
			combo.AutoRefreshLimit = 0
		}
		if combo.Name == "" && len(combo.Models) == 0 && combo.AutoRefreshTier == "" {
			continue
		}
		out = append(out, combo)
	}
	return out
}

func normalizeComboModels(models []string) []string {
	out := make([]string, 0, len(models))
	seen := map[string]bool{}
	for _, model := range models {
		model = strings.TrimSpace(model)
		if model == "" || seen[strings.ToLower(model)] {
			continue
		}
		seen[strings.ToLower(model)] = true
		out = append(out, model)
	}
	return out
}

// IsModelDisabled reports whether model is currently disabled in this combo.
func (c *ModelCombo) IsModelDisabled(model string) bool {
	if c == nil {
		return false
	}
	target := strings.ToLower(strings.TrimSpace(model))
	for _, d := range c.DisabledModels {
		if strings.ToLower(strings.TrimSpace(d)) == target {
			return true
		}
	}
	return false
}

// EnabledModels returns the combo's models excluding any disabled models,
// preserving the user's order.
func (c *ModelCombo) EnabledModels() []string {
	if c == nil || len(c.Models) == 0 {
		return nil
	}
	if len(c.DisabledModels) == 0 {
		return append([]string(nil), c.Models...)
	}
	disabled := make(map[string]bool, len(c.DisabledModels))
	for _, d := range c.DisabledModels {
		disabled[strings.ToLower(strings.TrimSpace(d))] = true
	}
	out := make([]string, 0, len(c.Models))
	for _, m := range c.Models {
		if !disabled[strings.ToLower(strings.TrimSpace(m))] {
			out = append(out, m)
		}
	}
	return out
}

// ValidateCombos keeps combo names usable as model names: present, unique,
// free of separators, and never standing for another combo.
func ValidateCombos(combos []*ModelCombo) error {
	if len(combos) > maxCombos {
		return fmt.Errorf("combos: at most %d combos", maxCombos)
	}
	names := map[string]bool{}
	for _, combo := range combos {
		names[strings.ToLower(strings.TrimSpace(combo.Name))] = true
	}
	for i, combo := range combos {
		name := strings.TrimSpace(combo.Name)
		where := fmt.Sprintf("combos[%d]", i+1)
		if name != "" {
			where = fmt.Sprintf("combos[%d] (%s)", i+1, name)
		}
		tier := strings.ToLower(strings.TrimSpace(combo.AutoRefreshTier))
		switch {
		case name == "":
			return fmt.Errorf("%s: name is required", where)
		case len(name) > maxComboName:
			return fmt.Errorf("%s: name must be at most %d characters", where, maxComboName)
		case strings.ContainsAny(name, " \t\r\n,"):
			return fmt.Errorf("%s: name must not contain spaces or commas", where)
		case modelalias.IsMetaName(name):
			return fmt.Errorf("%s: %s is a reserved model name", where, name)
		case modelalias.IsTierName(name):
			return fmt.Errorf("%s: %s is a reserved auto-model router name", where, name)
		case tier != "" && !modelalias.IsTierName(tier):
			return fmt.Errorf("%s: auto_refresh_tier must be auto-best, auto-cheap, or free", where)
		case combo.AutoRefreshLimit < 0 || combo.AutoRefreshLimit > maxComboModels:
			return fmt.Errorf("%s: auto_refresh_limit must be 0..%d", where, maxComboModels)
		case len(combo.Models) == 0 && tier == "":
			return fmt.Errorf("%s: add at least one model", where)
		case len(combo.Models) > maxComboModels:
			return fmt.Errorf("%s: at most %d models", where, maxComboModels)
		}
		for j, other := range combos {
			if j < i && strings.EqualFold(strings.TrimSpace(other.Name), name) {
				return fmt.Errorf("%s: another combo already uses this name", where)
			}
		}
		for _, model := range combo.Models {
			if names[strings.ToLower(model)] {
				return fmt.Errorf("%s: %s is a combo; a combo cannot contain another combo", where, model)
			}
		}
	}
	return nil
}

// ComboModels returns the enabled models a combo name stands for, in the order
// they should be tried. It returns nil for every name that is not a combo or
// has no enabled models.
func (c *Config) ComboModels(name string) []string {
	name = strings.TrimSpace(name)
	if name == "" || c == nil {
		return nil
	}
	for _, combo := range c.Combos {
		if strings.EqualFold(strings.TrimSpace(combo.Name), name) {
			enabled := combo.EnabledModels()
			if len(enabled) == 0 {
				return nil
			}
			return enabled
		}
	}
	return nil
}

// ComboNames lists the combo names that have at least one enabled model, for
// the model list clients are shown.
func (c *Config) ComboNames() []string {
	if c == nil {
		return nil
	}
	out := make([]string, 0, len(c.Combos))
	for _, combo := range c.Combos {
		if name := strings.TrimSpace(combo.Name); name != "" && len(combo.EnabledModels()) > 0 {
			out = append(out, name)
		}
	}
	return out
}
