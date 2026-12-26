package modelalias

import (
	"slices"
	"testing"
)

func TestModelPathAndDeliveryDecorationNames(t *testing.T) {
	for _, tc := range []struct{ raw, base, display string }{
		{"opencode/glm-5.3-flash:free", "glm-5.3-flash", "glm-5.3-flash"},
		{"provider/nested/glm-5.3-flash:free:nitro", "glm-5.3-flash", "glm-5.3-flash"},
		{"/models/Orpheus-3b-German-FT-Q8_0.gguf", "Orpheus-3b-German-FT-Q8_0", "orpheus-3b-german-ft-q8_0"},
		{"./models/bge-m3-q8_0.gguf", "bge-m3-q8_0", "bge-m3-q8_0"},
		{`C:\models\Orpheus-3b-German-FT-Q8_0.GGUF`, "Orpheus-3b-German-FT-Q8_0", "orpheus-3b-german-ft-q8_0"},
		{"https://host.invalid/models/model-Q4_K_M.gguf?download=1", "model-Q4_K_M", "model-q4_k_m"},
		{"/models/model-IQ2_XXS.gguf.zst", "model-IQ2_XXS", "model-iq2_xxs"},
		{"provider/model.safetensors", "model", "model"},
		{"model.gguf:free", "model", "model"},
		{"model:free.gguf", "model", "model"},
		{"gpt-oss:20b", "gpt-oss:20b", "gpt-oss-20b"},
		{"llama3:8b-instruct-q4_K_M", "llama3:8b-instruct-q4_K_M", "llama3-8b-instruct-q4_k_m"},
		{"qwen3:0.6b", "qwen3:0.6b", "qwen3-0.6b"},
		{"gemini-2.5-pro", "gemini-2.5-pro", "gemini-2.5-pro"},
		{"model:custom", "model:custom", "model-custom"},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			if got := BaseName(tc.raw); got != tc.base {
				t.Fatalf("base=%q, want %q", got, tc.base)
			}
			if got := DisplayName(tc.raw); got != tc.display {
				t.Fatalf("display=%q, want %q", got, tc.display)
			}
			if FamilyKey(tc.raw) != FamilyKey(tc.display) {
				t.Fatal("display and raw route belong to different families")
			}
		})
	}
}

func TestAutomaticGroupsPreserveAllAdvertisedRawRoutes(t *testing.T) {
	raw := []string{"glm-5.3-flash", "opencode/glm-5.3-flash:free", "z-ai/glm-5.3-flash", "vendor/glm-5-3-flash:nitro"}
	catalog := Build(raw, nil)
	if len(catalog.Models) != 1 || catalog.Models[0] != "glm-5.3-flash" {
		t.Fatalf("equivalent model names did not group: %v", catalog.Models)
	}
	for _, name := range raw {
		if !slices.Contains(catalog.Aliases["glm-5.3-flash"], name) {
			t.Fatalf("raw route %q was lost", name)
		}
	}
	for _, name := range []string{"provider/glm-5.3-flash:free", "/models/model-Q8_0.gguf"} {
		one := Build([]string{name}, nil)
		candidates := Candidates(one.Models, one.Aliases, DisplayName(name), false)
		if len(candidates) != 1 || candidates[0] != name {
			t.Fatalf("decorated route invented an unadvertised ID: %q -> %v", name, candidates)
		}
	}
}

func TestModelGroupingPreservesDifferentWeightsAndQuantizations(t *testing.T) {
	for _, pair := range [][2]string{
		{"model-q8_0.gguf", "model-q4_k_m.gguf"},
		{"model-q8_0.gguf", "model-q8_o.gguf"},
		{"llama3:8b", "llama3:70b"},
		{"glm-5.3", "glm-5.3-flash"},
		{"glm-5.3-flash", "glm-5.3-flash-free"},
		{"model:custom", "model"},
	} {
		if FamilyKey(pair[0]) == FamilyKey(pair[1]) {
			t.Fatalf("different model identities merged: %v", pair)
		}
	}
}

func TestStoredAutomaticAliasGroupsAdoptCleanNames(t *testing.T) {
	raw := "opencode/glm-5.3-flash:free"
	models, aliases := Normalize([]string{"glm-5.3-flash-free"}, map[string][]string{"glm-5.3-flash-free": {raw}})
	if !slices.Equal(models, []string{"glm-5.3-flash"}) || !slices.Equal(aliases["glm-5.3-flash"], []string{raw}) {
		t.Fatalf("legacy generated group did not migrate: %v %v", models, aliases)
	}
	models, aliases = Normalize([]string{"bge-m3-q8.0.gguf"}, map[string][]string{"bge-m3-q8.0.gguf": {"./models/bge-m3-q8_0.gguf"}})
	if !slices.Equal(models, []string{"bge-m3-q8_0"}) || !slices.Equal(aliases["bge-m3-q8_0"], []string{"./models/bge-m3-q8_0.gguf"}) {
		t.Fatalf("legacy file group did not migrate: %v %v", models, aliases)
	}
	models, aliases = Normalize([]string{"glm-5.3-flash-free"}, map[string][]string{"glm-5.3-flash-free": {raw, "glm-5.3-flash-free"}})
	if len(models) != 2 || !slices.Contains(models, "glm-5.3-flash") || !slices.Contains(models, "glm-5.3-flash-free") || !slices.Equal(aliases["glm-5.3-flash"], []string{raw}) {
		t.Fatalf("delivery tag swallowed a real hyphenated variant: %v %v", models, aliases)
	}
	models, aliases = Normalize([]string{"production"}, map[string][]string{"production": {raw}})
	if !slices.Equal(models, []string{"production"}) || !slices.Equal(aliases["production"], []string{raw}) {
		t.Fatal("custom alias was renamed")
	}
}
