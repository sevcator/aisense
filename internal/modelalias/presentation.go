package modelalias

import (
	"sort"
	"strings"
	"unicode/utf8"
)

var modelDistinguishers = map[string]bool{
	"mini": true, "nano": true, "micro": true, "small": true,
	"flash": true,
	"large": true, "xl": true, "xxl": true,
	"vision": true, "audio": true, "video": true, "image": true,
	"live": true, "embed": true, "search": true,
}

const maxPresentationSuffixes = 12

// PresentationNames cleans a picker without changing catalogs, aliases or policy.
// A variant is grouped only when its base is also known, unless
// options.AutomaticVariants is enabled — in which case all variants sharing the
// same AnalyzeVariant RootKey collapse into their canonical root name.
func PresentationNames(models []string, options VariantOptions) []string {
	if options.AutomaticVariants {
		return automaticVariantPresentationNames(models, options)
	}
	presentRaw := map[string]bool{}
	for _, raw := range models {
		presentRaw[strings.ToLower(BaseName(raw))] = true
	}
	allPrefixes := options.AllPrefixes()
	families := map[string][]string{}
	for _, raw := range models {
		if IsMetaName(raw) {
			continue
		}
		base := strings.ToLower(BaseName(raw))
		// Strip date suffix first (e.g., -2026-07-09).
		var dateSuffix string
		if m := dateSuffixRE.FindStringSubmatch(base); m != nil {
			dateSuffix = m[1]
			base = base[:len(base)-len(m[0])]
		}
		var suffixes []string
		for cut := strings.LastIndex(base, "-"); cut > 0; cut = strings.LastIndex(base, "-") {
			cat := variantCategoryOf(base[cut+1:], options.AllSuffixes())
			if cat == "" {
				break
			}
			suffixes = append([]string{base[cut+1:]}, suffixes...)
			base = base[:cut]
		}
		if dateSuffix != "" {
			suffixes = append(suffixes, dateSuffix)
		}
		if len(suffixes) > maxPresentationSuffixes {
			suffixes = suffixes[len(suffixes)-maxPresentationSuffixes:]
		}
		// Strip enabled parts of a chain without swallowing disabled categories.
		// A partial chain can group only into another actually advertised name.
		var grouped func(string, int, bool) bool
		grouped = func(prefix string, index int, removed bool) bool {
			if index == len(suffixes) {
				return removed && presentRaw[prefix]
			}
			suffix := suffixes[index]
			return (options.enabled(suffix) && grouped(prefix, index+1, true)) || grouped(prefix+"-"+suffix, index+1, removed)
		}
		if grouped(base, 0, false) {
			continue
		}
		// Try stripping recognized prefix words from the front.
		if len(allPrefixes) > 0 {
			pfxBase := base
			stripped := false
			for {
				cut := strings.Index(pfxBase, "-")
				if cut <= 0 {
					break
				}
				if !options.prefixEnabled(pfxBase[:cut]) {
					break
				}
				pfxBase = pfxBase[cut+1:]
				stripped = true
			}
			if stripped && grouped(pfxBase, 0, true) {
				continue
			}
		}
		name := DisplayName(raw)
		if IsThinking(raw) {
			name += "-thinking"
		}
		if name == "" || IsMetaName(name) {
			continue
		}
		keyName := name
		if options.DateEnabled() {
			if m := dateSuffixRE.FindStringSubmatch(strings.ToLower(name)); m != nil && IsDateSuffix(m[1]) {
				keyName = name[:len(name)-len(m[0])]
			}
		}
		_, guard := fuzzyNormalize(keyName)
		key := FamilyKey(keyName) + guard
		if IsThinking(name) {
			key += "-thinking"
		}
		families[key] = append(families[key], keyName)
	}
	names := []string{}
	present := map[string]bool{}
	for _, family := range families {
		name := PreferredDisplayName(family)
		if IsThinking(family[0]) {
			name += "-thinking"
		}
		names = append(names, name)
		present[name] = true
	}
	sort.Strings(names)
	visible := names[:0]
	for _, name := range names {
		// 0g is an explicit provider wrapper, not a 95% spelling match.
		if strings.HasPrefix(name, "0g-") && present[strings.TrimPrefix(name, "0g-")] {
			continue
		}
		if r, sz := utf8.DecodeRuneInString(name); r != utf8.RuneError && sz > 1 && sz < len(name) && name[sz] == '-' {
			if present[name[sz+1:]] {
				continue
			}
		}
		visible = append(visible, name)
	}
	// Only isolated, mutually unique pairs merge. Never merge ambiguous clusters
	// transitively, or let a hidden intermediate spelling absorb another model.
	peers := make([][]int, len(visible))
	for i, name := range visible {
		for j := i + 1; j < len(visible); j++ {
			if _, ok := FuzzyMatchAtPercent([]string{visible[j]}, name, options.EffectiveTextMatchPercentage()); ok {
				peers[i] = append(peers[i], j)
				peers[j] = append(peers[j], i)
			}
		}
	}
	out := []string{}
	for i, name := range visible {
		if len(peers[i]) == 1 {
			j := peers[i][0]
			if len(peers[j]) == 1 && preferredLess(visible[j], name) {
				continue
			}
		}
		out = append(out, name)
	}
	// Wrapper merge: hide a model whose display name equals short+"-"+extra
	// when "extra" contains no model-distinguishing words (mini, vision, …)
	// and no variant category the operator chose to keep visible.
	drop := make(map[int]bool)
	for j, long := range out {
		if drop[j] {
			continue
		}
		for i, short := range out {
			if i == j || drop[i] || len(short) >= len(long) {
				continue
			}
			if !strings.HasPrefix(long, short+"-") {
				continue
			}
			extra := long[len(short)+1:]
			keep := false
			for _, word := range strings.Split(extra, "-") {
				if modelDistinguishers[word] {
					keep = true
					break
				}
				if len(word) >= 2 && (word[0] == 'v' || word[0] == 'V') && word[1] >= '0' && word[1] <= '9' {
					keep = true
					break
				}
				if cat := VariantCategoryFull(word, options.AllSuffixes()); cat != "" && !options.enabled(word) {
					keep = true
					break
				}
			}
			if !keep {
				drop[j] = true
				break
			}
		}
	}
	if len(drop) > 0 {
		kept := out[:0]
		for i, name := range out {
			if !drop[i] {
				kept = append(kept, name)
			}
		}
		out = kept
	}
	return out
}

// automaticVariantPresentationNames collapses every raw variant sharing the
// same AnalyzeVariant RootKey into a single canonical display root so /v1/models
// and UI pickers expose one clean entry per model family while automatic
// variant routing selects the optimal underlying raw route at request time.
func automaticVariantPresentationNames(models []string, options VariantOptions) []string {
	type group struct {
		bare  []string
		roots []string
	}
	groups := map[string]*group{}
	for _, raw := range models {
		if IsMetaName(raw) {
			continue
		}
		info := AnalyzeVariant(raw)
		rootKey := info.RootKey
		displayRoot := strings.TrimSpace(info.DisplayRoot)
		if rootKey == "" || displayRoot == "" {
			name := DisplayName(raw)
			if name == "" || IsMetaName(name) {
				continue
			}
			rootKey = FamilyKey(name)
			displayRoot = name
		}
		if rootKey == "" || IsMetaName(displayRoot) {
			continue
		}
		g := groups[rootKey]
		if g == nil {
			g = &group{}
			groups[rootKey] = g
		}
		g.roots = append(g.roots, displayRoot)
		if info.VariantCount == 0 {
			if bare := DisplayName(raw); bare != "" && !IsMetaName(bare) {
				g.bare = append(g.bare, bare)
			}
		}
	}
	names := make([]string, 0, len(groups))
	for _, g := range groups {
		var chosen string
		if len(g.bare) > 0 {
			chosen = PreferredDisplayName(g.bare)
		} else {
			chosen = PreferredDisplayName(g.roots)
		}
		if chosen != "" {
			names = append(names, chosen)
		}
	}
	sort.Strings(names)
	// Deduplicate isolated fuzzy pairs (e.g. qwen-3.8-max vs qwen3.8-max).
	peers := make([][]int, len(names))
	for i, name := range names {
		for j := i + 1; j < len(names); j++ {
			if _, ok := FuzzyMatchAtPercent([]string{names[j]}, name, options.EffectiveTextMatchPercentage()); ok {
				peers[i] = append(peers[i], j)
				peers[j] = append(peers[j], i)
			}
		}
	}
	out := make([]string, 0, len(names))
	for i, name := range names {
		if len(peers[i]) == 1 {
			j := peers[i][0]
			if len(peers[j]) == 1 && preferredLess(names[j], name) {
				continue
			}
		}
		out = append(out, name)
	}
	return out
}
