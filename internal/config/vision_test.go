package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestVisionFallbacksDefaultWhileAbsent(t *testing.T) {
	var models ModelsCfg
	want := []string{"glm-5v-turbo", "glm-4.6v", "glm-4.5v"}
	for _, name := range []string{"glm-5.3", "GLM-5.3", "zai/glm-5.3", "glm-5.3-thinking"} {
		got, textOnly := models.VisionFallbacksFor(name)
		if !textOnly || !slices.Equal(got, want) {
			t.Errorf("%s: %v %v", name, got, textOnly)
		}
	}
	for _, name := range []string{"glm-5.2", "glm-5v-turbo", "deepseek-v4-pro", "glm-5.3-flash", "glm-5.3-flashx"} {
		if _, textOnly := models.VisionFallbacksFor(name); textOnly {
			t.Errorf("%s must not be declared text-only", name)
		}
	}
	for _, name := range []string{"glm-5v-turbo", "glm-4.6v", "openai/glm-4.5v", "glm-5.3-flash", "z-ai/glm-5.3-flash-thinking", "glm-5.3-flashx"} {
		if !models.VisionCapable(name) {
			t.Errorf("%s is a vision fallback", name)
		}
	}
	if models.VisionCapable("glm-5.3") {
		t.Error("the text-only model is not a vision model")
	}
}

func TestExplicitTextOnlyOverrideCanRestrictNativeFlashVision(t *testing.T) {
	models := ModelsCfg{VisionFallbacks: map[string][]string{"glm-5.3-flash": {"custom-vision-model"}}}
	if models.VisionCapable("z-ai/glm-5.3-flash") {
		t.Fatal("an explicit text-only override was ignored")
	}
	if fallbacks, textOnly := models.VisionFallbacksFor("glm-5.3-flash"); !textOnly || !slices.Equal(fallbacks, []string{"custom-vision-model"}) {
		t.Fatal("explicit vision fallback settings were changed")
	}
}

func TestVisionFallbacksCanBeTurnedOffAndSurviveSaves(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	m, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Update(func(c *Config) error {
		c.Models.VisionFallbacks = map[string][]string{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// An unrelated settings save must not drop or reset the choice.
	if err := m.Update(func(c *Config) error {
		c.Models.FastMode = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"vision_fallbacks": {}`) {
		t.Fatalf("an empty map must be written so it stays off:\n%s", raw)
	}
	reloaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, textOnly := reloaded.Get().Models.VisionFallbacksFor("glm-5.3"); textOnly {
		t.Fatal("{} must turn the built-in fallbacks off after a reload")
	}

	var custom ModelsCfg
	if err := json.Unmarshal([]byte(`{"vision_fallbacks":{"kimi-k3":["kimi-k3-vision"]}}`), &custom); err != nil {
		t.Fatal(err)
	}
	if got, textOnly := custom.VisionFallbacksFor("kimi-k3"); !textOnly || !slices.Equal(got, []string{"kimi-k3-vision"}) {
		t.Fatalf("custom map: %v %v", got, textOnly)
	}
	if _, textOnly := custom.VisionFallbacksFor("glm-5.3"); textOnly {
		t.Fatal("a custom map replaces the defaults")
	}
}
