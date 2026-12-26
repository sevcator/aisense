package modelalias

import (
	"fmt"
	"slices"
	"testing"
)

func TestVariantToggleMatrix(t *testing.T) {
	base := "deepseek-v4-flash"
	models := []string{base, "0g-" + base, base + "-low", base + "-high", base + "-free", base + "-exp", base + "-turbo", base + "-fast", base + "-low-free-fast", base + "-vision-exp", "orphan-free", base + "-mini"}
	for mask := 0; mask < 16; mask++ {
		t.Run(fmt.Sprint(mask), func(t *testing.T) {
			o := VariantOptions{Reasoning: mask&1 != 0, Other: mask&2 != 0, Fast: mask&4 != 0, Bad: mask&8 != 0}
			list := PresentationNames(models, o)
			for suffix, hidden := range map[string]bool{"low": o.Reasoning, "high": o.Reasoning, "free": o.Bad, "exp": o.Other, "turbo": o.Other, "fast": o.Fast} {
				if slices.Contains(list, base+"-"+suffix) == hidden {
					t.Fatalf("%s: %v", suffix, list)
				}
			}
			for _, name := range []string{base, base + "-vision-exp", "orphan-free", base + "-mini"} {
				if !slices.Contains(list, name) {
					t.Fatalf("lost %s: %v", name, list)
				}
			}
			if slices.Contains(list, "0g-"+base) || slices.Contains(list, base+"-vision") {
				t.Fatal(list)
			}
			partial := PresentationNames([]string{base, base + "-low", base + "-free", base + "-low-free", base + "-free-low"}, o)
			for _, chain := range []string{"low-free", "free-low"} {
				if slices.Contains(partial, base+"-"+chain) == (o.Reasoning || o.Bad) {
					t.Fatalf("partial chain %s: %v", chain, partial)
				}
			}
			want := base
			if o.Reasoning {
				want += "-low"
			}
			if o.Bad {
				want += "-free"
			} else if o.Other {
				want += "-exp"
			}
			if o.Fast {
				want += "-fast"
			}
			catalog := append(append([]string{}, models...), want)
			routes := CandidatesBoost(catalog, nil, base, false, o.Suffixes("low"))
			if len(routes) == 0 || routes[0] != want {
				t.Fatalf("routes %v want %s", routes, want)
			}
			routes = CandidatesBoost(catalog, nil, base+"-high", false, o.Suffixes("low"))
			if routes[0] != base+"-high" {
				t.Fatal(routes)
			}
			for _, route := range BoostedVariantCandidates(catalog, nil, base, false, o.Suffixes("")) {
				if slices.Contains([]string{base + "-low", base + "-high", base + "-low-free-fast"}, route) {
					t.Fatalf("invented effort: %v", route)
				}
			}
		})
	}
	if list := PresentationNames([]string{base + "-vision", base + "-vision-exp"}, VariantOptions{Other: true}); !slices.Equal(list, []string{base + "-vision"}) {
		t.Fatal(list)
	}
}

func TestSplitVariantDateAndCodex(t *testing.T) {
	cases := []struct {
		name     string
		wantBase string
		wantSfx  []string
	}{
		{"gpt-5.6-sol", "gpt-5.6-sol", nil},
		{"gpt-5.6-sol-2026-07-09", "gpt-5.6-sol", []string{"2026-07-09"}},
		{"gpt-5.6-sol-low", "gpt-5.6-sol", []string{"low"}},
		{"gpt-5.1-codex", "gpt-5.1", []string{"codex"}},
		{"gpt-5.1-codex-high", "gpt-5.1", []string{"codex", "high"}},
		{"gemini-3.8-flash-thinking-low", "gemini-3.8-flash", []string{"thinking", "low"}},
	}
	for _, tc := range cases {
		base, sfx := SplitVariant(tc.name, false)
		if base != tc.wantBase {
			t.Fatalf("SplitVariant(%q) base = %q, want %q", tc.name, base, tc.wantBase)
		}
		if !slices.Equal(sfx, tc.wantSfx) {
			t.Fatalf("SplitVariant(%q) suffixes = %v, want %v", tc.name, sfx, tc.wantSfx)
		}
	}
}

func TestVariantCategoryFull(t *testing.T) {
	cases := []struct {
		suffix string
		want   string
	}{
		{"low", "reasoning"},
		{"nothinking", "bad"},
		{"codex", "codex"},
		{"coding", "codex"},
		{"free", "bad"},
		{"chat", "bad"},
		{"latest", "other"},
		{"all", "other"},
		{"preview", "other"},
		{"fast", "fast"},
		{"2026-07-09", "date"},
		{"260828", "date"},
		{"20240620", "date"},
		{"batch", "other"},
		{"instruct", "other"},
		{"it", "other"},
		{"plus", "other"},
		{"beta", "other"},
		{"reasoning", "other"},
		{"reasoner", "other"},
		{"highspeed", "other"},
		{"long", "other"},
		{"online", "other"},
		{"code", "codex"},
	}
	for _, tc := range cases {
		got := VariantCategoryFull(tc.suffix, nil)
		if got != tc.want {
			t.Fatalf("VariantCategoryFull(%q) = %q, want %q", tc.suffix, got, tc.want)
		}
	}
	if got := VariantCategoryFull("mysfx", []string{"mysfx"}); got != "custom" {
		t.Fatalf("custom suffix: got %q", got)
	}
}

func TestDefaultLevelsIncludeCommonAPISuffixesAsOptionalVariants(t *testing.T) {
	if DefaultLevels[1].Enabled {
		t.Fatal("new API suffixes must not be enabled by default")
	}
	for _, suffix := range []string{"instruct", "it", "plus", "beta", "reasoning", "reasoner", "highspeed", "long", "online"} {
		if !slices.Contains(DefaultLevels[1].Suffixes, suffix) {
			t.Fatalf("API suffix %q missing from optional variants", suffix)
		}
	}
	if !slices.Contains(DefaultLevels[3].Suffixes, "code") {
		t.Fatal("code suffix missing from coding variants")
	}
}

func TestPresentationDateAndCodexVariants(t *testing.T) {
	models := []string{
		"gpt-5.6-sol",
		"gpt-5.6-sol-2026-07-09",
		"gpt-5.6-sol-low",
		"gpt-5.6-sol-high",
		"gpt-5.1-codex",
		"gpt-5.1-codex-high",
		"gpt-5.1",
		"gemini-3.8-flash",
		"gemini-3.8-flash-thinking-high",
		"gemini-3.8-flash-thinking-low",
	}
	// Date on, codex off, reasoning on: date and reasoning hidden, codex shown
	o := VariantOptions{Date: true, Reasoning: true}
	list := PresentationNames(models, o)
	if slices.Contains(list, "gpt-5.6-sol-2026-07-09") {
		t.Fatalf("date variant should be hidden: %v", list)
	}
	if slices.Contains(list, "gpt-5.6-sol-low") {
		t.Fatalf("reasoning variant should be hidden: %v", list)
	}
	if !slices.Contains(list, "gpt-5.6-sol") {
		t.Fatalf("base should be visible: %v", list)
	}
	if !slices.Contains(list, "gpt-5.1-codex") {
		t.Fatalf("codex should be visible when codex_variants off: %v", list)
	}

	// Codex on: gpt-5.1-codex hidden when base gpt-5.1 exists
	o2 := VariantOptions{Date: true, Reasoning: true, Codex: true}
	list2 := PresentationNames(models, o2)
	if slices.Contains(list2, "gpt-5.1-codex") {
		t.Fatalf("codex variant should be hidden: %v", list2)
	}
	if !slices.Contains(list2, "gpt-5.1") {
		t.Fatalf("base should be visible: %v", list2)
	}
}

func TestSortDateVariants(t *testing.T) {
	names := []string{
		"gpt-5.6-sol-2026-01-15",
		"gpt-5.6-sol-2026-07-09",
		"gpt-5.6-sol-2025-12-01",
		"gpt-5.6-sol",
	}
	SortDateVariants(names)
	if names[0] != "gpt-5.6-sol-2026-07-09" {
		t.Fatalf("newest should be first: %v", names)
	}
	if names[1] != "gpt-5.6-sol-2026-01-15" {
		t.Fatalf("second newest should follow: %v", names)
	}
}

func TestVariantOptionsEqual(t *testing.T) {
	a := VariantOptions{Reasoning: true, Order: []string{"original", "codex"}, Custom: []string{"mysfx"}}
	b := VariantOptions{Reasoning: true, Order: []string{"original", "codex"}, Custom: []string{"mysfx"}}
	if !a.Equal(b) {
		t.Fatal("identical should be equal")
	}
	b.Order = []string{"codex", "original"}
	if a.Equal(b) {
		t.Fatal("different order should not be equal")
	}
}

func TestGemini38FlashCollapsesToOne(t *testing.T) {
	models := []string{
		"gemini-3.8-flash",
		"gemini-3.8-flash-antigravity",
		"gemini-3.8-flash-api",
		"gemini-3.8-flash-lite-tts",
		"gemini-3.8-flash-thinking-high",
		"gemini-3.8-flash-thinking-low",
		"gemini-3.8-flash-thinking-medium",
		"gemini-3.8-flash-batch",
		"gemini-3.8-flash-high",
	}
	o := VariantOptions{
		Reasoning: true,
		Other:     true,
		Fast:      true,
		Date:      true,
		Custom:    []string{"openai"},
	}
	list := PresentationNames(models, o)
	if len(list) != 1 || list[0] != "gemini-3.8-flash" {
		t.Fatalf("expected [gemini-3.8-flash], got %v", list)
	}
}

func TestWrapperMergeRespectsCategories(t *testing.T) {
	models := []string{"gpt-5.1", "gpt-5.1-codex", "gpt-5.1-codex-high"}
	// codex OFF: gpt-5.1-codex stays visible
	o := VariantOptions{Reasoning: true}
	list := PresentationNames(models, o)
	if !slices.Contains(list, "gpt-5.1-codex") {
		t.Fatalf("codex should stay visible when codex_variants=false: %v", list)
	}
	// codex ON: gpt-5.1-codex hidden
	o2 := VariantOptions{Reasoning: true, Codex: true}
	list2 := PresentationNames(models, o2)
	if slices.Contains(list2, "gpt-5.1-codex") {
		t.Fatalf("codex should be hidden when codex_variants=true: %v", list2)
	}
}

func TestSuffixWrapperMerge(t *testing.T) {
	models := []string{"gemini-3.8-flash", "次-gemini-3.8-flash"}
	list := PresentationNames(models, VariantOptions{})
	if len(list) != 1 || list[0] != "gemini-3.8-flash" {
		t.Fatalf("prefix wrapper should merge: %v", list)
	}
}

func TestGPT56SolCollapsesToOne(t *testing.T) {
	models := []string{
		"gpt-5.6-sol",
		"gpt-5.6-sol-batch",
		"gpt-5.6-sol-fast",
		"gpt-5.6-sol-high-openai-compact",
		"gpt-5.6-sol-low-openai-compact",
		"gpt-5.6-sol-max-openai-compact",
		"gpt-5.6-sol-medium-openai-compact",
		"gpt-5.6-sol-pro",
		"gpt-5.6-sol-pro-batch",
		"gpt-5.6-sol-ultra",
		"gpt-5.6-sol-ultra-openai-compact",
		"gpt-5.6-sol-xhigh",
		"gpt-5.6-sol-xhigh-openai-compact",
		"gpt-5.6-sol-2026-07-09",
	}
	o := VariantOptions{
		Reasoning: true,
		Other:     true,
		Fast:      true,
		Date:      true,
		Bad:       true,
		Custom:    []string{"openai"},
	}
	list := PresentationNames(models, o)
	if len(list) != 1 || list[0] != "gpt-5.6-sol" {
		t.Fatalf("expected [gpt-5.6-sol], got %v", list)
	}
}

func TestDateOnlyVariantsCollapseWithoutBase(t *testing.T) {
	models := []string{
		"claude-3.5-sonnet-20240620",
		"claude-3.5-sonnet-20241022",
	}
	o := VariantOptions{Date: true, Reasoning: true, Other: true}
	list := PresentationNames(models, o)
	if len(list) != 1 || list[0] != "claude-3.5-sonnet" {
		t.Fatalf("expected [claude-3.5-sonnet], got %v", list)
	}
}

func TestCustomVariantSuffix(t *testing.T) {
	models := []string{"test-model", "test-model-nightly", "test-model-low"}
	o := VariantOptions{Custom: []string{"nightly"}}
	list := PresentationNames(models, o)
	if slices.Contains(list, "test-model-nightly") {
		t.Fatalf("custom variant should be hidden: %v", list)
	}
	if !slices.Contains(list, "test-model") {
		t.Fatalf("base should stay: %v", list)
	}
}

func TestPrefixVariantRouting(t *testing.T) {
	base := "gpt-5"
	models := []string{base, "free-" + base, base + "-high"}
	catalog := Build(models, nil)
	o := VariantOptions{Levels: []VariantLevel{
		{Suffixes: []string{"low", "high"}, Enabled: true},
		{Suffixes: []string{"free"}, Prefixes: []string{"free"}, Enabled: true},
	}}
	// Routing: Suffixes should include ^free prefix candidate.
	sfx := o.Suffixes("")
	hasPrefix := false
	for _, s := range sfx {
		if s == "^free" {
			hasPrefix = true
		}
	}
	if !hasPrefix {
		t.Fatalf("Suffixes should contain ^free, got %v", sfx)
	}
	// BoostedVariantCandidates should resolve free-gpt-5 via ^free.
	routes := BoostedVariantCandidates(catalog.Models, catalog.Aliases, base, false, sfx)
	found := false
	for _, r := range routes {
		if r == "free-"+base {
			found = true
		}
	}
	if !found {
		t.Fatalf("prefix route free-gpt-5 not found in %v", routes)
	}
}

func TestPrefixVariantPresentation(t *testing.T) {
	base := "gpt-5"
	models := []string{base, "free-" + base, "free-" + base + "-high"}
	o := VariantOptions{Levels: []VariantLevel{
		{Suffixes: []string{"low", "high"}, Enabled: true},
		{Suffixes: []string{"free"}, Prefixes: []string{"free"}, Enabled: true},
	}}
	list := PresentationNames(models, o)
	if len(list) != 1 || list[0] != base {
		t.Fatalf("prefix variants should collapse: got %v, want [%s]", list, base)
	}
	// When level is disabled, prefix variants stay visible.
	o2 := VariantOptions{Levels: []VariantLevel{
		{Suffixes: []string{"low", "high"}, Enabled: true},
		{Suffixes: []string{"free"}, Prefixes: []string{"free"}, Enabled: false},
	}}
	list2 := PresentationNames(models, o2)
	if !slices.Contains(list2, "free-"+base) {
		t.Fatalf("disabled prefix should keep model visible: got %v", list2)
	}
}

func TestLevelsCollapseUnlistedEffortWords(t *testing.T) {
	// Persisted configs may have the old reasoning level (low/medium/high only).
	// Suffixes like max/ultra/xhigh are effortWords but weren't listed. The
	// category fallback in enabled() must still collapse them.
	oldReasoningLevel := VariantLevel{Suffixes: []string{"low", "medium", "high", "thinking"}, Enabled: true}
	otherLevel := VariantLevel{Suffixes: []string{"exp", "batch", "pro"}, Enabled: true}
	badLevel := VariantLevel{Suffixes: []string{"free", "compact"}, Enabled: true}

	models := []string{
		"glm-5.3",
		"glm-5.3-flash",
		"glm-5.3-flash-max",
		"glm-5.3-max",
		"gpt-5.6-sol",
		"gpt-5.6-sol-ultra",
		"gpt-5.6-sol-xhigh",
		"gpt-5.6-sol-max-openai-compact",
		"gpt-5.6-terra",
		"gpt-5.6-terra-ultra",
	}
	o := VariantOptions{Levels: []VariantLevel{oldReasoningLevel, otherLevel, badLevel}}
	list := PresentationNames(models, o)
	for _, want := range []string{"glm-5.3", "glm-5.3-flash", "gpt-5.6-sol", "gpt-5.6-terra"} {
		if !slices.Contains(list, want) {
			t.Fatalf("missing %s in %v", want, list)
		}
	}
	for _, gone := range []string{"glm-5.3-max", "glm-5.3-flash-max", "gpt-5.6-sol-ultra", "gpt-5.6-sol-xhigh", "gpt-5.6-sol-max-openai-compact", "gpt-5.6-terra-ultra"} {
		if slices.Contains(list, gone) {
			t.Fatalf("%s should be hidden: %v", gone, list)
		}
	}
}

func TestPersistedAbsorbedBase(t *testing.T) {
	base := "deepseek-v4-flash"
	catalog := Build([]string{base + "-free", "0g-" + base}, map[string][]string{base + "-free": {base + "-free", base}, "0g-" + base: {"0g-" + base}})
	for _, bad := range []bool{false, true} {
		o := VariantOptions{Bad: bad}
		want := []string{base}
		if !bad {
			want = append(want, base+"-free")
		}
		if got := PresentationNames(ListingNames(catalog.Models, catalog.Aliases), o); !slices.Equal(got, want) {
			t.Fatalf("list %v want %v", got, want)
		}
		routes := CandidatesBoost(catalog.Models, catalog.Aliases, base, false, o.Suffixes(""))
		first := base
		if bad {
			first += "-free"
		}
		if routes[0] != first {
			t.Fatalf("routes %v want %s", routes, first)
		}
	}
}
