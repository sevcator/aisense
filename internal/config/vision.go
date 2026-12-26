package config

import "aisense/internal/modelalias"

// DefaultVisionFallbacks applies while models.vision_fallbacks is absent.
// GLM 5.3 Flash/FlashX retain images natively and need no substitute model.
func DefaultVisionFallbacks() map[string][]string {
	return map[string][]string{
		"glm-5.3": {"glm-5v-turbo", "glm-4.6v", "glm-4.5v"},
	}
}

// The map is shared between configuration copies, so it is only ever read.
func (c ModelsCfg) visionFallbacks() map[string][]string {
	if c.VisionFallbacks == nil {
		return DefaultVisionFallbacks()
	}
	return c.VisionFallbacks
}

// VisionFallbacksFor reports whether model is declared text-only and, if so,
// the vision models that answer its image requests, in order. Names compare by
// model family, so case, provider prefixes and thinking suffixes do not matter.
func (c ModelsCfg) VisionFallbacksFor(model string) ([]string, bool) {
	family := modelalias.FamilyKey(model)
	if family == "" {
		return nil, false
	}
	for name, fallbacks := range c.visionFallbacks() {
		if modelalias.FamilyKey(name) == family {
			return append([]string(nil), fallbacks...), true
		}
	}
	return nil, false
}

// Native multimodal models and configured vision fallbacks retain their
// images across provider failover. Explicit text-only overrides still apply.
func (c ModelsCfg) VisionCapable(model string) bool {
	family := modelalias.FamilyKey(model)
	if family == "" {
		return false
	}
	if family == modelalias.FamilyKey("glm-5.3-flash") || family == modelalias.FamilyKey("glm-5.3-flashx") {
		_, textOnly := c.VisionFallbacksFor(model)
		return !textOnly
	}
	for _, fallbacks := range c.visionFallbacks() {
		for _, fallback := range fallbacks {
			if modelalias.FamilyKey(fallback) == family {
				return true
			}
		}
	}
	return false
}
