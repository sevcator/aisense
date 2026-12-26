package config

import (
	"path"
	"strings"
	"unicode"

	"aisense/internal/modelalias"
)

// TierModelNames is the shared catalog membership for auto-best and auto-cheap.
// Ordering differs between tiers; visibility, exclusions and agent admission do not.
func (c ModelsCfg) TierModelNames(up *Upstream) []string {
	if !up.ModelsVisible() {
		return nil
	}
	var names []string
	for _, name := range up.VisibleModelNames() {
		eligible, _ := c.AgentTierDecision(name)
		if !eligible || !up.AllowedByWhitelist(name) {
			continue
		}
		blocked := false
		for _, pattern := range up.BlockedModels {
			if pattern == "*" || modelalias.Matches(pattern, name) {
				blocked = true
				break
			}
		}
		if !blocked {
			names = append(names, name)
		}
	}
	return names
}

// FreeTierModelNames collects all visible chat models on up (including raw
// alias spellings like ":free" / "-free") that are not excluded by operator
// ignore/whitelist/blacklist rules. Unlike auto-best/auto-cheap, free does not drop
// non-coding models under tier_agent_filter so all free models remain reachable.
func (c ModelsCfg) FreeTierModelNames(up *Upstream) []string {
	if !up.ModelsVisible() {
		return nil
	}
	seen := map[string]bool{}
	var names []string
	consider := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" || name == "*" || seen[name] {
			return
		}
		if !modelalias.SelectableModel(name) || c.IgnoredForTiers(name) || !up.AllowedByWhitelist(name) {
			return
		}
		for _, pattern := range up.BlockedModels {
			if pattern == "*" || modelalias.Matches(pattern, name) {
				return
			}
		}
		seen[name] = true
		names = append(names, name)
	}
	for _, name := range up.VisibleModelNames() {
		consider(name)
		for _, raw := range up.ModelAliases[name] {
			consider(raw)
		}
	}
	return names
}

// IgnoredForTiers applies the automatic-routing ignore list to a client-facing
// model or a raw upstream route. Like other model policies, provider prefixes,
// case, punctuation and thinking suffixes do not change identity. A * matches
// any remainder, including model versions, sizes and variant suffixes.
func (c ModelsCfg) IgnoredForTiers(model string) bool {
	return tierPatternsMatch(c.TierIgnoredModels, model)
}

// AgentTierDecision runs before price/generation ordering and again on raw
// routes. Operator exclusions win over manual admissions and the filter toggle.
func (c ModelsCfg) AgentTierDecision(model string) (bool, string) {
	if !modelalias.SelectableModel(model) {
		return false, "not_chat"
	}
	if c.IgnoredForTiers(model) {
		return false, "operator_ignored"
	}
	if c.TierAgentFilter != nil && !*c.TierAgentFilter {
		return true, "filter_disabled"
	}
	if tierPatternsMatch(c.TierAgentAllowModels, model) {
		return true, "operator_approved"
	}
	return modelalias.AgentEligibility(model)
}

func tierPatternsMatch(patterns []string, model string) bool {
	if modelalias.FamilyKey(model) == "" {
		return false
	}
	for _, pattern := range patterns {
		pattern = strings.TrimSpace(modelalias.BaseName(pattern))
		if pattern == "" {
			continue
		}
		if !strings.Contains(pattern, "*") {
			if modelalias.Matches(pattern, model) {
				return true
			}
			continue
		}
		parts := strings.Split(pattern, "*")
		for i, part := range parts {
			parts[i] = tierPatternName(part)
		}
		matched, _ := path.Match(strings.Join(parts, "*"), tierPatternName(model))
		if matched {
			return true
		}
	}
	return false
}

// Wildcards preserve word order. FamilyKey sorts words, which would put the
// parameter-size suffix of gpt-oss-20b before gpt/oss and defeat gpt-oss-*.
func tierPatternName(name string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return r
		}
		return -1
	}, modelalias.DisplayName(name))
}
