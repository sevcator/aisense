package modelalias

import (
	"regexp"
	"slices"
	"sort"
	"strings"
)

// VariantLevel groups a set of suffix and prefix words into a toggleable level.
type VariantLevel struct {
	Suffixes []string `json:"suffixes"`
	Prefixes []string `json:"prefixes,omitempty"`
	Enabled  bool     `json:"enabled"`
}

// DefaultLevels is the initial set of levels when no custom config exists.
var DefaultLevels = []VariantLevel{
	{Suffixes: []string{"low", "medium", "high", "max", "ultra", "xhigh", "minimal", "thinking", "extended", "extra"}, Enabled: true},
	{Suffixes: []string{"exp", "turbo", "batch", "pro", "latest", "all", "preview", "instruct", "it", "plus", "beta", "reasoning", "reasoner", "highspeed", "long", "online"}},
	{Suffixes: []string{"fast"}},
	{Suffixes: []string{"codex", "coding", "code"}},
	{Suffixes: []string{"@date"}, Enabled: true},
	{Suffixes: []string{"free", "compact", "nothinking", "chat"}},
}

// DefaultVariantOrder is kept for backward compatibility.
var DefaultVariantOrder = []string{"original", "codex", "reasoning", "date", "other", "bad"}

type VariantOptions struct {
	// Legacy fields (used when Levels is nil)
	Reasoning bool
	Other     bool
	Fast      bool
	Codex     bool
	Date      bool
	Bad       bool
	Order     []string
	Custom    []string

	Levels              []VariantLevel // when set, overrides legacy fields
	TextMatchPercentage int
	// AutomaticVariants collapses all raw variants sharing the same
	// AnalyzeVariant RootKey into a single canonical model name in /v1/models
	// and UI pickers, since the proxy automatically routes to the best variant.
	AutomaticVariants bool
}

func (o VariantOptions) EffectiveTextMatchPercentage() int {
	return NormalizeTextMatchPercentage(o.TextMatchPercentage)
}

func variantRoot(name string) string {
	name = strings.ToLower(BaseName(name))
	if m := dateSuffixRE.FindStringSubmatch(name); m != nil {
		name = name[:len(name)-len(m[0])]
	}
	for cut := strings.LastIndex(name, "-"); cut > 0; cut = strings.LastIndex(name, "-") {
		if variantCategory(name[cut+1:]) == "" {
			break
		}
		name = name[:cut]
	}
	return FamilyKey(name)
}

// ListingNames recovers advertised variant identities from persisted alias
// groups, including bases absorbed by older shorthand inference.
func ListingNames(models []string, aliases map[string][]string) []string {
	out := append([]string{}, models...)
	for _, model := range models {
		for _, raw := range aliases[model] {
			if variantRoot(raw) == variantRoot(model) {
				out = append(out, raw)
			}
		}
	}
	return out
}

// dateSuffixRE matches a trailing date stamp: -YYYY-MM-DD or -YYMMDD.
var dateSuffixRE = regexp.MustCompile(`-(\d{4}-\d{2}-\d{2}|\d{8}|\d{6})$`)

// variantCategoryOf classifies a suffix word or date stamp into a category.
// Custom suffixes are checked via the options argument; pass nil when the
// options are not available.
func variantCategoryOf(s string, custom []string) string {
	if s == "free" || s == "compact" || s == "nothinking" || s == "chat" {
		return "bad"
	}
	if effortWords[s] || s == "thinking" ||
		s == "extended" || s == "extra" {
		return "reasoning"
	}
	if s == "codex" || s == "coding" || s == "code" {
		return "codex"
	}
	if s == "exp" || s == "turbo" ||
		s == "batch" || s == "pro" ||
		s == "latest" || s == "all" || s == "preview" ||
		s == "instruct" || s == "it" || s == "plus" || s == "beta" ||
		s == "reasoning" || s == "reasoner" || s == "highspeed" ||
		s == "long" || s == "online" {
		return "other"
	}
	if s == "fast" {
		return "fast"
	}
	for _, c := range custom {
		if s == c {
			return "custom"
		}
	}
	return ""
}

// variantCategory is the zero-custom-suffix form used by existing callers.
func variantCategory(s string) string {
	return variantCategoryOf(s, nil)
}

// IsDateSuffix reports whether s looks like a date stamp (YYYY-MM-DD or YYMMDD).
func IsDateSuffix(s string) bool {
	if len(s) == 10 && s[4] == '-' && s[7] == '-' &&
		s[0] >= '0' && s[0] <= '9' && s[5] >= '0' && s[5] <= '9' && s[8] >= '0' && s[8] <= '9' {
		return true
	}
	if len(s) == 8 {
		for i := 0; i < 8; i++ {
			if s[i] < '0' || s[i] > '9' {
				return false
			}
		}
		return s[0] >= '2'
	}
	if len(s) == 6 {
		for i := 0; i < 6; i++ {
			if s[i] < '0' || s[i] > '9' {
				return false
			}
		}
		return s[0] >= '2'
	}
	return false
}

// VariantCategoryFull classifies a suffix (word or date) with custom support.
func VariantCategoryFull(s string, custom []string) string {
	if IsDateSuffix(s) {
		return "date"
	}
	return variantCategoryOf(s, custom)
}

func (o VariantOptions) enabled(s string) bool {
	if o.Levels != nil {
		if IsDateSuffix(s) {
			for _, l := range o.Levels {
				for _, sfx := range l.Suffixes {
					if sfx == "@date" {
						return l.Enabled
					}
				}
			}
			return false
		}
		for _, l := range o.Levels {
			for _, sfx := range l.Suffixes {
				if sfx == s {
					return l.Enabled
				}
			}
			for _, pfx := range l.Prefixes {
				if pfx == s {
					return l.Enabled
				}
			}
		}
		// Suffix not listed in any level but has a recognized built-in
		// category (e.g. "max"/"ultra"/"xhigh" are effortWords → reasoning).
		// Inherit the enabled state of the level whose suffixes share that
		// category so persisted configs that predate the suffix work correctly.
		if cat := variantCategoryOf(s, nil); cat != "" {
			for _, l := range o.Levels {
				for _, sfx := range l.Suffixes {
					if variantCategoryOf(sfx, nil) == cat {
						return l.Enabled
					}
				}
			}
		}
		return false
	}
	cat := VariantCategoryFull(s, o.Custom)
	switch cat {
	case "reasoning":
		return o.Reasoning
	case "codex":
		return o.Codex
	case "other":
		return o.Other
	case "fast":
		return o.Fast
	case "date":
		return o.Date
	case "bad":
		return o.Bad
	case "custom":
		return true
	}
	return false
}

// DateEnabled reports whether date variants are active.
func (o VariantOptions) DateEnabled() bool {
	if o.Levels != nil {
		for _, l := range o.Levels {
			for _, sfx := range l.Suffixes {
				if sfx == "@date" {
					return l.Enabled
				}
			}
		}
		return false
	}
	return o.Date
}

// AllSuffixes returns all non-built-in suffix words from levels,
// suitable for passing to variantCategoryOf as custom.
func (o VariantOptions) AllSuffixes() []string {
	if o.Levels == nil {
		return o.Custom
	}
	var out []string
	for _, l := range o.Levels {
		for _, sfx := range l.Suffixes {
			if sfx != "@date" && variantCategory(sfx) == "" {
				out = append(out, sfx)
			}
		}
		for _, pfx := range l.Prefixes {
			if variantCategory(pfx) == "" {
				out = append(out, pfx)
			}
		}
	}
	return out
}

// AllPrefixes returns all prefix words from levels.
func (o VariantOptions) AllPrefixes() []string {
	if o.Levels == nil {
		return nil
	}
	var out []string
	for _, l := range o.Levels {
		out = append(out, l.Prefixes...)
	}
	return out
}

// prefixEnabled reports whether s is a recognized prefix with its level on.
func (o VariantOptions) prefixEnabled(s string) bool {
	if o.Levels == nil {
		return false
	}
	for _, l := range o.Levels {
		for _, pfx := range l.Prefixes {
			if pfx == s {
				return l.Enabled
			}
		}
	}
	return false
}

// Equal reports whether two VariantOptions are identical.
func (o VariantOptions) Equal(other VariantOptions) bool {
	if o.EffectiveTextMatchPercentage() != other.EffectiveTextMatchPercentage() {
		return false
	}
	if o.Levels != nil || other.Levels != nil {
		if len(o.Levels) != len(other.Levels) {
			return false
		}
		for i := range o.Levels {
			a, b := o.Levels[i], other.Levels[i]
			if a.Enabled != b.Enabled || !slices.Equal(a.Suffixes, b.Suffixes) || !slices.Equal(a.Prefixes, b.Prefixes) {
				return false
			}
		}
		return true
	}
	if o.Reasoning != other.Reasoning || o.Other != other.Other || o.Fast != other.Fast ||
		o.Codex != other.Codex || o.Date != other.Date || o.Bad != other.Bad {
		return false
	}
	if len(o.Order) != len(other.Order) || len(o.Custom) != len(other.Custom) {
		return false
	}
	for i, v := range o.Order {
		if v != other.Order[i] {
			return false
		}
	}
	for i, v := range o.Custom {
		if v != other.Custom[i] {
			return false
		}
	}
	return true
}

// SortDateVariants sorts date-stamped variant names newest (lexically largest)
// first. Non-date names keep their relative order.
func SortDateVariants(names []string) {
	sort.SliceStable(names, func(i, j int) bool {
		di := extractDateSuffix(names[i])
		dj := extractDateSuffix(names[j])
		if di != "" && dj != "" {
			return di > dj // newest first
		}
		return false
	})
}

func extractDateSuffix(name string) string {
	if m := dateSuffixRE.FindStringSubmatch(name); m != nil {
		return m[1]
	}
	return ""
}

// Suffixes ranks requested effort, then other representative suffixes, then speed.
// Permutations are matched against advertised routes, never network-probed.
func (o VariantOptions) Suffixes(effort string) []string {
	if o.Levels != nil {
		return o.suffixesFromLevels(effort)
	}
	var efforts []string
	if o.Reasoning {
		efforts = effortSuffixes[strings.ToLower(strings.TrimSpace(effort))]
	}
	others := []string{""}
	if o.Other {
		others = []string{"exp", "turbo", ""}
	}
	if o.Bad {
		others = append([]string{"free"}, others...)
	}
	var out []string
	var permutations func([]string, string)
	permutations = func(parts []string, prefix string) {
		if len(parts) == 0 {
			if prefix != "" {
				out = append(out, prefix)
			}
			return
		}
		for i, part := range parts {
			rest := append([]string{}, parts[:i]...)
			rest = append(rest, parts[i+1:]...)
			next := part
			if prefix != "" {
				next = prefix + "-" + part
			}
			permutations(rest, next)
		}
	}
	for _, effort := range append(append([]string(nil), efforts...), "") {
		for _, other := range others {
			parts := []string{}
			if effort != "" {
				parts = append(parts, effort)
			}
			if other != "" {
				parts = append(parts, other)
			}
			if o.Fast {
				permutations(append(append([]string{}, parts...), "fast"), "")
			}
			permutations(parts, "")
		}
	}
	return out
}

func isEffortSuffix(s string) bool {
	return effortWords[s] || s == "thinking" || s == "extended" || s == "extra"
}

func (o VariantOptions) suffixesFromLevels(effort string) []string {
	var efforts []string
	effortIdx := -1
	for i, l := range o.Levels {
		if !l.Enabled {
			continue
		}
		for _, sfx := range l.Suffixes {
			if isEffortSuffix(sfx) {
				effortIdx = i
				efforts = effortSuffixes[strings.ToLower(strings.TrimSpace(effort))]
				break
			}
		}
		if effortIdx >= 0 {
			break
		}
	}
	others := []string{""}
	hasFast := false
	for i, l := range o.Levels {
		if !l.Enabled || i == effortIdx {
			continue
		}
		added := false
		for _, sfx := range l.Suffixes {
			if sfx == "@date" {
				continue
			}
			if sfx == "fast" {
				hasFast = true
				if len(l.Suffixes) == 1 || (len(l.Suffixes) == 2 && l.Suffixes[0] == "@date") {
					continue
				}
			}
			if !added {
				others = append([]string{sfx}, others...)
				added = true
			}
		}
		if !hasFast {
			for _, sfx := range l.Suffixes {
				if sfx == "fast" {
					hasFast = true
					break
				}
			}
		}
	}
	var out []string
	var permute func([]string, string)
	permute = func(parts []string, prefix string) {
		if len(parts) == 0 {
			if prefix != "" {
				out = append(out, prefix)
			}
			return
		}
		for i, p := range parts {
			rest := append(append([]string{}, parts[:i]...), parts[i+1:]...)
			next := p
			if prefix != "" {
				next = prefix + "-" + p
			}
			permute(rest, next)
		}
	}
	for _, eff := range append(append([]string(nil), efforts...), "") {
		for _, other := range others {
			parts := []string{}
			if eff != "" {
				parts = append(parts, eff)
			}
			if other != "" {
				parts = append(parts, other)
			}
			if hasFast {
				permute(append(append([]string{}, parts...), "fast"), "")
			}
			permute(parts, "")
		}
	}
	// Prefix candidates: prepend enabled prefix words to the base.
	for _, l := range o.Levels {
		if !l.Enabled {
			continue
		}
		for _, pfx := range l.Prefixes {
			out = append(out, "^"+pfx)
		}
	}
	return out
}
