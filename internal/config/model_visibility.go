package config

import (
	"crypto/sha256"
	"fmt"

	"aisense/internal/modelalias"
)

func KeyFingerprint(key string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(key))) }

func (u *Upstream) KeyModelBlocked(key, raw string) bool {
	if len(u.KeyBlockedModels) == 0 {
		return false
	}
	for _, blocked := range u.KeyBlockedModels[KeyFingerprint(key)] {
		if blocked == raw {
			return true
		}
	}
	return false
}

func (u *Upstream) ModelKeyAvailable(raw string) bool {
	if len(u.KeyBlockedModels) == 0 {
		return true
	}
	keys := NormalizeAPIKeys(u.APIKeys)
	if u.AuthMode == "none" || u.AuthMode == "oauth" || u.AuthMode == "passthrough" || len(keys) == 0 {
		keys = []string{""}
	}
	for _, key := range keys {
		if !u.KeyModelBlocked(key, raw) {
			return true
		}
	}
	return false
}

func (u *Upstream) ModelsVisible() bool {
	if u == nil || !u.Enabled || u.HiddenInvalid {
		return false
	}
	if u.AuthMode != "swap" {
		return true
	}
	return len(NormalizeAPIKeys(u.APIKeys)) > 0
}

// allowedByWhitelist reports whether the upstream's AllowedModels list admits
// the model. An empty list means no whitelist is configured: everything not
// blacklisted passes.
func (u *Upstream) AllowedByWhitelist(model string) bool {
	if u == nil || len(u.AllowedModels) == 0 {
		return true
	}
	for _, allowed := range u.AllowedModels {
		if allowed == "*" || modelalias.Matches(allowed, model) {
			return true
		}
	}
	return false
}

func (u *Upstream) ModelVisible(model string) bool {
	if !u.ModelsVisible() {
		return false
	}
	blocked := func(candidate string) bool {
		for _, b := range u.BlockedModels {
			if b == "*" || modelalias.Matches(b, candidate) {
				return true
			}
		}
		return false
	}
	if blocked(model) {
		return false
	}
	if !u.AllowedByWhitelist(model) {
		return false
	}
	var blocks []map[string]bool
	hasKeyBlocks := len(u.KeyBlockedModels) > 0
	if hasKeyBlocks {
		keys := NormalizeAPIKeys(u.APIKeys)
		if u.AuthMode == "none" || u.AuthMode == "oauth" || u.AuthMode == "passthrough" || len(keys) == 0 {
			keys = []string{""}
		}
		blocks = make([]map[string]bool, len(keys))
		for i, key := range keys {
			blocks[i] = map[string]bool{}
			for _, raw := range u.KeyBlockedModels[KeyFingerprint(key)] {
				blocks[i][raw] = true
			}
		}
	}
	rawKeyAvailable := func(raw string) bool {
		if !hasKeyBlocks {
			return true
		}
		for _, kb := range blocks {
			if !kb[raw] {
				return true
			}
		}
		return false
	}
	for _, m := range u.Models {
		if blocked(m) {
			continue
		}
		routes := u.ModelAliases[m]
		if len(routes) == 0 {
			routes = []string{m}
		}
		modelHasRoute := false
		for _, raw := range routes {
			if blocked(raw) || !rawKeyAvailable(raw) {
				continue
			}
			modelHasRoute = true
			if raw == "*" || modelalias.Matches(raw, model) {
				return true
			}
		}
		if modelHasRoute && (m == "*" || modelalias.Matches(m, model)) {
			return true
		}
	}
	return false
}

// Compute presentation candidates once per catalog, rather than rescanning the
// entire catalog for each listed model. Never mutate the operator's raw aliases.
func (u *Upstream) VisibleModelNames() []string {
	if !u.ModelsVisible() {
		return nil
	}
	keys := NormalizeAPIKeys(u.APIKeys)
	if u.AuthMode == "none" || u.AuthMode == "oauth" || u.AuthMode == "passthrough" || len(keys) == 0 {
		keys = []string{""}
	}
	blocks := make([]map[string]bool, len(keys))
	for i, key := range keys {
		blocks[i] = map[string]bool{}
		for _, raw := range u.KeyBlockedModels[KeyFingerprint(key)] {
			blocks[i][raw] = true
		}
	}
	blocked := func(model string) bool {
		for _, b := range u.BlockedModels {
			if b == "*" || modelalias.Matches(b, model) {
				return true
			}
		}
		return false
	}
	var models []string
	aliases := map[string][]string{}
	for _, model := range u.Models {
		if blocked(model) {
			continue
		}
		if !u.AllowedByWhitelist(model) {
			continue
		}
		routes := u.ModelAliases[model]
		if len(routes) == 0 {
			routes = []string{model}
		}
		for _, raw := range routes {
			if blocked(raw) || !u.AllowedByWhitelist(raw) {
				continue
			}
			for _, keyBlocks := range blocks {
				if !keyBlocks[raw] {
					aliases[model] = append(aliases[model], raw)
					break
				}
			}
		}
		if len(aliases[model]) > 0 {
			models = append(models, model)
		}
	}
	return modelalias.ListingNames(models, aliases)
}
