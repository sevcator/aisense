package modelalias

import (
	"reflect"
	"testing"
)

func TestAnalyzeVariantAndFamilySeparation(t *testing.T) {
	samePairs := [][2]string{
		{"gpt-5.6-sol", "gpt-5.6-sol-free"},
		{"gpt-5.6-sol", "openai/gpt-5.6-sol:free"},
		{"gpt-5.6-sol", "gpt-5.6-sol-batch"},
		{"gpt-5.6-sol", "gpt-5.6-sol:batch"},
		{"gpt-5.6-sol", "gpt-5.6-sol-low"},
		{"gpt-5.6-sol", "gpt-5.6-sol-low-priority"},
		{"gpt-5.6-sol", "gpt-5.6-sol-high-fast"},
		{"gpt-5.6-sol", "gpt-5.6-sol-none-priority"},
		{"gpt-5.6-sol", "gpt-5.6-sol-for-coding"},
		{"gpt-5.6-sol", "gpt-5.6-sol-customtools"},
		{"gpt-5.6-sol", "gpt-5.6-sol-thinking"},
		{"gpt-5.6-sol", "gpt-5.6-sol-think"},
		{"gpt-5.6-sol", "no-think/gpt-5.6-sol"},
		{"gpt-5.6-sol", "gpt-5.6-sol-1m"},
		{"gpt-5.6-sol", "gpt-5.6-sol[1M]"},
		{"gpt-5.6-sol", "0g-gpt-5.6-sol"},
		{"gpt-5.6-sol", "kiro/gpt-5.6-sol-2026-07-09"},
		// Variants on top of distinct sub-models (nano, pro, mini, flash, etc.) stay in their own model family:
		{"gpt-5.6-nano", "gpt-5.6-nano-low"},
		{"gpt-5.6-nano", "gpt-5.6-nano-free"},
		{"gpt-5.6-nano", "gpt-5.6-nano-thinking"},
		{"gpt-5.6-nano", "gpt-5.6-nano-batch"},
		{"gpt-5.6-pro", "gpt-5.6-pro:free"},
		{"gpt-5.6-pro", "gpt-5.6-pro-low"},
		{"gpt-5.6-pro", "gpt-5.6-pro-thinking"},
		{"gemini-2.5-flash", "gemini-2.5-flash-low"},
		{"claude-opus-4-6", "anthropic/claude-4.6-opus:free"},
		{"claude-opus-4-6", "claude-opus-4-6-20260709"},
		{"claude-fable-5-1", "claude-fable-5-1[1M]"},
		{"deepseek-v3.2", "deepseek-ai/DeepSeek-V3.2-nothinking"},
		{"deepseek-v3.2", "Pro/deepseek-ai/DeepSeek-V3.2:tee"},
		{"kimi-k2", "moonshotai/kimi-k2-0905-preview"},
		{"glm-4.7", "no-think/zai-org/GLM-4.7:free"},
		{"glm-4.7", "zai-glm-4.7-2603"},
		{"qwen3:8b", "qwen3:8b:free"},
		{"qwen3:8b", "qwen3:8b-q8_0"},
	}
	for _, pair := range samePairs {
		if !SameVariantRoot(pair[0], pair[1]) {
			t.Errorf("expected SameVariantRoot(%q, %q) == true (roots %q vs %q)",
				pair[0], pair[1], AnalyzeVariant(pair[0]).RootKey, AnalyzeVariant(pair[1]).RootKey)
		}
	}

	distinctPairs := [][2]string{
		{"gpt-5.6-sol", "gpt-5.6-luna"},
		{"gpt-5.6", "gpt-5.6-pro"},
		{"gpt-5.6", "gpt-5.6-nano"},
		{"gpt-5.6", "gpt-5.6-mini"},
		{"gpt-5.6", "gpt-5.6-micro"},
		{"gpt-5.6", "gpt-5.6-small"},
		{"gpt-5.6", "gpt-5.6-large"},
		{"gpt-5.6", "gpt-5.6-xl"},
		{"gpt-5.6", "gpt-5.6-plus"},
		{"gpt-5.6", "gpt-5.6-air"},
		{"gpt-5.6", "gpt-5.6-flash"},
		{"gpt-5.6", "gpt-5.6-flashx"},
		{"gpt-5.6", "gpt-5.6-lite"},
		{"gpt-5.6", "gpt-5.6-turbo"},
		{"gpt-5.6-sol", "gpt-5.6-sol-pro"},
		{"gpt-5.6-nano", "gpt-5.6-mini"},
		{"gpt-5.6-nano", "gpt-5.6-pro"},
		{"qwen3.8", "qwen3.8-max"},
		{"qwen3.7-max", "qwen3.7-plus"},
		{"qwen3-coder", "qwen3"},
		{"glm-4.5", "glm-4.5-air"},
		{"gemini-2.5-pro", "gemini-2.5-flash"},
		{"gemini-2.5-flash", "gemini-2.5-flash-lite"},
		{"gemini-4-hydrogen", "gemini-4-neon"},
		{"claude-fable-5-1m", "claude-fable-5-1[1M]"},
		{"qwen3:8b", "qwen3:32b"},
		{"mistral-medium-2508", "mistral-large-2508"},
		{"mistral-medium-2508", "mistral-small-2506"},
	}
	for _, pair := range distinctPairs {
		if SameVariantRoot(pair[0], pair[1]) {
			t.Errorf("expected SameVariantRoot(%q, %q) == false (both %q)",
				pair[0], pair[1], AnalyzeVariant(pair[0]).RootKey)
		}
	}
}

func TestOrderVariantModelsThinkPriceSpecialtiesAndEfforts(t *testing.T) {
	catalog := []string{
		"gpt-5.6-sol",
		"gpt-5.6-sol-free",
		"openai/gpt-5.6-sol:free",
		"gpt-5.6-sol-thinking:free",
		"no-think/gpt-5.6-sol:free",
		"gpt-5.6-sol-thinking",
		"no-think/gpt-5.6-sol",
		"gpt-5.6-sol-batch",
		"gpt-5.6-sol-1m",
		"gpt-5.6-sol-low",
		"gpt-5.6-sol-low-priority",
		"gpt-5.6-sol-medium",
		"gpt-5.6-sol-high",
		"gpt-5.6-sol-xhigh",
		"gpt-5.6-sol-max",
		"gpt-5.6-sol-none-priority",
		"gpt-5.6-sol-for-coding",
		"gpt-5.6-sol-customtools",
		"gpt-5.6-sol-search",
		"gpt-5.6-sol-vision",
		"gpt-5.6-sol-speech",
		"gpt-5.6-sol-short",
		"gpt-5.6-sol-preview",
		"gpt-5.6-sol-canary", // unrecognized variant - must sit last after no-think
		"gpt-5.6-sol:weird",  // unrecognized colon tag - must sit last after no-think
		"gpt-5.6-sol-pro",    // separate model - must be excluded
		"gpt-5.6-luna",       // different family - must be excluded
	}

	t.Run("default order puts no-think (including free) at bottom and unrecognized variants last after no-think", func(t *testing.T) {
		got := OrderVariantModels(catalog, "gpt-5.6-sol", VariantSelectionContext{TextBytes: 512})
		if len(got) < 3 || got[0] != "gpt-5.6-sol-thinking:free" {
			t.Fatalf("expected thinking:free first, got %v", got[:min(6, len(got))])
		}
		if got[2] != "openai/gpt-5.6-sol:free" && got[1] != "gpt-5.6-sol-free" {
			t.Fatalf("expected standard free variants next, got %v", got[:min(6, len(got))])
		}
		idxPaidThink := -1
		idxPaidStd := -1
		idxLow := -1
		idxVision := -1
		idxSearch := -1
		idxNoThinkFree := -1
		idxPaidNoThink := -1
		idxCanary := -1
		idxWeirdTag := -1
		for i, m := range got {
			switch m {
			case "no-think/gpt-5.6-sol:free":
				idxNoThinkFree = i
			case "gpt-5.6-sol-thinking":
				idxPaidThink = i
			case "gpt-5.6-sol":
				idxPaidStd = i
			case "no-think/gpt-5.6-sol":
				idxPaidNoThink = i
			case "gpt-5.6-sol-low":
				idxLow = i
			case "gpt-5.6-sol-vision":
				idxVision = i
			case "gpt-5.6-sol-search":
				idxSearch = i
			case "gpt-5.6-sol-canary":
				idxCanary = i
			case "gpt-5.6-sol:weird":
				idxWeirdTag = i
			case "gpt-5.6-sol-speech", "gpt-5.6-sol-pro", "gpt-5.6-luna":
				t.Fatalf("excluded/separate model %q leaked into gpt-5.6-sol variants: %v", m, got)
			}
		}
		if !(idxPaidThink > 0 && idxPaidThink < idxPaidStd && idxPaidStd < idxLow && idxLow < idxSearch && idxSearch < idxNoThinkFree && idxNoThinkFree < idxPaidNoThink && idxPaidNoThink < idxCanary && idxCanary < idxWeirdTag && idxVision < idxNoThinkFree) {
			t.Fatalf("unexpected ordering indices paidThink=%d paidStd=%d low=%d vision=%d search=%d noThinkFree=%d paidNoThink=%d canary=%d weird=%d in %v",
				idxPaidThink, idxPaidStd, idxLow, idxVision, idxSearch, idxNoThinkFree, idxPaidNoThink, idxCanary, idxWeirdTag, got)
		}
	})

	t.Run("no-think stays below normal/batch/none even when free, big context, or thinking disabled", func(t *testing.T) {
		local := []string{
			"no-think/gpt-5.6-sol:free",
			"gpt-5.6-sol-nothinking",
			"gpt-5.6-sol-batch",
			"gpt-5.6-sol-none-priority",
			"gpt-5.6-sol",
			"gpt-5.6-sol-canary",
		}
		// Big context + enable_thinking disabled (EffortNone): still puts no-think below normal/batch/none and unrecognized after no-think.
		got := OrderVariantModels(local, "gpt-5.6-sol", VariantSelectionContext{
			ContextTokens: 30_000,
			Effort:        EffortNone,
		})
		want := []string{
			"gpt-5.6-sol-batch",
			"gpt-5.6-sol-none-priority",
			"gpt-5.6-sol",
			"no-think/gpt-5.6-sol:free",
			"gpt-5.6-sol-nothinking",
			"gpt-5.6-sol-canary",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("no-think bottom guard failed:\ngot:  %v\nwant: %v", got, want)
		}
	})

	t.Run("distributes paid non-effort models by USD price ascending with think first and no-think at bottom", func(t *testing.T) {
		pricedCatalog := []string{
			"Pro/gpt-5.6-sol",
			"gpt-5.6-sol",
			"gpt-5.6-sol-thinking",
			"no-think/gpt-5.6-sol:free",
			"no-think/gpt-5.6-sol",
			"0g-gpt-5.6-sol",
			"gpt-5.6-sol-low",
		}
		prices := map[string]float64{
			"Pro/gpt-5.6-sol":           10.0,
			"gpt-5.6-sol":               2.0,
			"gpt-5.6-sol-thinking":      2.0,
			"no-think/gpt-5.6-sol:free": 0.0,
			"no-think/gpt-5.6-sol":      2.0,
			"0g-gpt-5.6-sol":            0.25,
			"gpt-5.6-sol-low":           0.05, // excluded from default price pool because -low is effort-locked!
		}

		got := OrderVariantModels(pricedCatalog, "gpt-5.6-sol", VariantSelectionContext{
			PriceUSD: func(raw string) (float64, bool) {
				v, ok := prices[raw]
				return v, ok
			},
		})
		want := []string{
			"0g-gpt-5.6-sol",            // $0.25 (cheapest normal paid)
			"gpt-5.6-sol-thinking",      // $2.00 + thinking
			"gpt-5.6-sol",               // $2.00 standard
			"Pro/gpt-5.6-sol",           // $10.00 (most expensive normal paid)
			"gpt-5.6-sol-low",           // excluded from default price sorting -> fallback
			"no-think/gpt-5.6-sol:free", // no-think free goes to bottom!
			"no-think/gpt-5.6-sol",      // no-think paid goes to bottom!
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("price distribution mismatch:\ngot:  %v\nwant: %v", got, want)
		}
	})

	t.Run("auto-detects context tokens, picks batch when large and avoids overflowing small windows", func(t *testing.T) {
		local := []string{"gpt-5.6-sol-free", "gpt-5.6-sol-16k", "gpt-5.6-sol-128k", "gpt-5.6-sol-batch", "gpt-5.6-sol-1m"}
		gotMed := OrderVariantModels(local, "gpt-5.6-sol", VariantSelectionContext{ContextTokens: 20_000})
		if gotMed[0] != "gpt-5.6-sol-batch" || gotMed[len(gotMed)-1] != "gpt-5.6-sol-16k" {
			t.Fatalf("expected batch first and 16k last for 20k tokens, got %v", gotMed)
		}
		gotHuge := OrderVariantModels(local, "gpt-5.6-sol", VariantSelectionContext{ContextTokens: 150_000})
		if gotHuge[0] != "gpt-5.6-sol-batch" || gotHuge[1] != "gpt-5.6-sol-1m" {
			t.Fatalf("expected batch then 1m for 150k tokens, got %v", gotHuge)
		}
		// 128k and 16k cannot fit 150k tokens so both must sit below normal 5.6-sol-free.
		idxFree, idx128k := -1, -1
		for i, m := range gotHuge {
			if m == "gpt-5.6-sol-free" {
				idxFree = i
			}
			if m == "gpt-5.6-sol-128k" {
				idx128k = i
			}
		}
		if !(idxFree >= 0 && idxFree < idx128k) {
			t.Fatalf("expected overflowing 128k demoted below normal model for 150k tokens: %v", gotHuge)
		}
	})

	t.Run("prefers batch and long context for bigger text", func(t *testing.T) {
		got := OrderVariantModels(catalog, "gpt-5.6-sol", VariantSelectionContext{TextBytes: 96 * 1024})
		if len(got) < 2 || got[0] != "gpt-5.6-sol-batch" || got[1] != "gpt-5.6-sol-1m" {
			t.Fatalf("expected batch then 1m for 96KB text, got %v", got[:min(4, len(got))])
		}
	})

	t.Run("prefers low reasoning variants including on sub-models like gpt-5.6-nano-low", func(t *testing.T) {
		got := OrderVariantModels(catalog, "gpt-5.6-sol", VariantSelectionContext{
			TextBytes: 1024,
			Effort:    EffortLow,
		})
		if len(got) < 2 || got[0] != "gpt-5.6-sol-low" || got[1] != "gpt-5.6-sol-low-priority" {
			t.Fatalf("expected low variants first, got %v", got[:min(4, len(got))])
		}

		nanoCatalog := []string{"gpt-5.6-nano", "gpt-5.6-nano-low", "gpt-5.6-nano-high", "gpt-5.6-sol-low"}
		gotNano := OrderVariantModels(nanoCatalog, "gpt-5.6-nano", VariantSelectionContext{Effort: EffortLow})
		wantNano := []string{"gpt-5.6-nano-low", "gpt-5.6-nano", "gpt-5.6-nano-high"}
		if !reflect.DeepEqual(gotNano, wantNano) {
			t.Fatalf("nano low ordering got %v, want %v", gotNano, wantNano)
		}
	})

	t.Run("activates vision speech and search only when special prompt or tool detected", func(t *testing.T) {
		local := []string{"gpt-5.6-sol", "gpt-5.6-sol-thinking", "gpt-5.6-sol-vision", "gpt-5.6-sol-speech", "gpt-5.6-sol-search"}

		plain := OrderVariantModels(local, "gpt-5.6-sol", VariantSelectionContext{})
		wantPlain := []string{"gpt-5.6-sol-thinking", "gpt-5.6-sol", "gpt-5.6-sol-vision", "gpt-5.6-sol-search"}
		if !reflect.DeepEqual(plain, wantPlain) {
			t.Fatalf("default order mismatch: got %v, want %v", plain, wantPlain)
		}

		withAudio := OrderVariantModels(local, "gpt-5.6-sol", VariantSelectionContext{HasAudio: true})
		if withAudio[0] != "gpt-5.6-sol-speech" {
			t.Fatalf("expected speech first with audio prompt/modality, got %v", withAudio)
		}

		withImages := OrderVariantModels(local, "gpt-5.6-sol", VariantSelectionContext{HasImages: true})
		if withImages[0] != "gpt-5.6-sol-vision" {
			t.Fatalf("expected vision first with images, got %v", withImages)
		}

		withSearch := OrderVariantModels(local, "gpt-5.6-sol", VariantSelectionContext{HasSearchTool: true})
		if withSearch[0] != "gpt-5.6-sol-search" {
			t.Fatalf("expected search first with search tool, got %v", withSearch)
		}
	})
}

func TestDateFreshnessOrdering(t *testing.T) {
	got := OrderVariantModels(
		[]string{"gpt-5.6-sol-2025-04-14", "gpt-5.6-sol-2026-07-09", "gpt-5.6-sol"},
		"gpt-5.6-sol",
		VariantSelectionContext{},
	)
	if got[0] != "gpt-5.6-sol" || got[1] != "gpt-5.6-sol-2026-07-09" || got[2] != "gpt-5.6-sol-2025-04-14" {
		t.Fatalf("unexpected date ordering: %v", got)
	}
	exactDate := OrderVariantModels(
		[]string{"gpt-5.6-sol-2025-04-14", "gpt-5.6-sol-2026-07-09", "gpt-5.6-sol"},
		"gpt-5.6-sol-2025-04-14",
		VariantSelectionContext{},
	)
	if exactDate[0] != "gpt-5.6-sol-2025-04-14" {
		t.Fatalf("expected requested explicit date first, got %v", exactDate)
	}
}

func TestVariantSpellingStemsAndRank(t *testing.T) {
	wantOpusDot := []string{"claude-opus-4.6", "claude-opus-4-6", "claude-4-6-opus", "claude-4.6-opus"}
	if got := VariantSpellingStems("claude-opus-4.6"); !reflect.DeepEqual(got, wantOpusDot) {
		t.Fatalf("VariantSpellingStems(claude-opus-4.6) = %v, want %v", got, wantOpusDot)
	}
	wantOpusDash := []string{"claude-opus-4-6", "claude-opus-4.6", "claude-4-6-opus", "claude-4.6-opus"}
	if got := VariantSpellingStems("claude-opus-4-6"); !reflect.DeepEqual(got, wantOpusDash) {
		t.Fatalf("VariantSpellingStems(claude-opus-4-6) = %v, want %v", got, wantOpusDash)
	}
	wantSwappedDash := []string{"claude-4-6-opus", "claude-4.6-opus", "claude-opus-4-6", "claude-opus-4.6"}
	if got := VariantSpellingStems("claude-4-6-opus"); !reflect.DeepEqual(got, wantSwappedDash) {
		t.Fatalf("VariantSpellingStems(claude-4-6-opus) = %v, want %v", got, wantSwappedDash)
	}
	wantSwappedDot := []string{"claude-4.6-opus", "claude-4-6-opus", "claude-opus-4.6", "claude-opus-4-6"}
	if got := VariantSpellingStems("claude-4.6-opus"); !reflect.DeepEqual(got, wantSwappedDot) {
		t.Fatalf("VariantSpellingStems(claude-4.6-opus) = %v, want %v", got, wantSwappedDot)
	}
	wantSonnet := []string{"claude-sonnet-4.6", "claude-sonnet-4-6", "claude-4-6-sonnet", "claude-4.6-sonnet"}
	if got := VariantSpellingStems("claude-sonnet-4.6"); !reflect.DeepEqual(got, wantSonnet) {
		t.Fatalf("VariantSpellingStems(claude-sonnet-4.6) = %v, want %v", got, wantSonnet)
	}

	cases := []struct {
		cand string
		want int
	}{
		{"claude-opus-4.6", 0},
		{"anthropic/claude-opus-4.6", 0},
		{"anthropic/claude-opus-4.6:batch", 0},
		{"claude-opus-4.6-thinking", 0},
		{"claude-opus-4.6[1M]", 0},
		{"ant/claude-opus-4-6", 1},
		{"claude-opus-4-6-thinking", 1},
		{"provider/claude-4-6-opus", 2},
		{"claude-4-6-opus-fast", 2},
		{"claude-4.6-opus", 3},
		{"provider/claude-4.6-opus:free", 3},
		{"aug/opus4.6", 4},
		{"opus4.6", 4},
	}
	for _, tc := range cases {
		if got := SpellingStemRank(tc.cand, "claude-opus-4.6"); got != tc.want {
			t.Fatalf("SpellingStemRank(%q, claude-opus-4.6) = %d, want %d", tc.cand, got, tc.want)
		}
	}
	if r := SpellingStemRank("claude-opus-4.6", "claude-opus-4"); r == 0 {
		t.Fatalf("claude-opus-4.6 must not match single-version stem claude-opus-4 (rank=%d)", r)
	}
}

func TestOrderVariantModelsSpellingStemOrder(t *testing.T) {
	catalog := []string{
		"aug/opus4.6",
		"claude-4.6-opus",
		"provider/claude-4-6-opus",
		"claude-4-6-opus-thinking",
		"ant/claude-opus-4-6",
		"claude-opus-4-6-thinking",
		"claude-opus-4.6-fast",
		"claude-opus-4.6-thinking",
		"anthropic/claude-opus-4.6",
		"claude-opus-4.6",
	}
	got := OrderVariantModels(catalog, "claude-opus-4.6", VariantSelectionContext{})
	if len(got) != len(catalog) {
		t.Fatalf("unexpected variant count: got %v (%d), want %d", got, len(got), len(catalog))
	}
	prevRank := 0
	for _, item := range got {
		rank := SpellingStemRank(item, "claude-opus-4.6")
		if rank < prevRank {
			t.Fatalf("spelling stem regressed at %q (rank %d < %d) in %v", item, rank, prevRank, got)
		}
		prevRank = rank
	}
	if prevRank != 4 {
		t.Fatalf("expected final shorthand rank 4 in %v, got %d", got, prevRank)
	}
}
