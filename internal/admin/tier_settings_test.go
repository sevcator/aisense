package admin

import (
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"aisense/internal/config"
)

func TestTierIgnoredModelsSettingsUpdatePreserveAndClear(t *testing.T) {
	s, cfg := testServer(t)
	for _, step := range []struct {
		body string
		want []string
	}{
		{`{"models":{"tier_ignored_models":["gpt-oss-*"]}}`, []string{"gpt-oss-*"}},
		{`{"models":{"fast_mode":true}}`, []string{"gpt-oss-*"}},
		{`{"models":{"variant_levels":[{"suffixes":["high"],"enabled":true}]}}`, []string{"gpt-oss-*"}},
		{`{"usage":{"enabled":true}}`, []string{"gpt-oss-*"}},
		{`{"models":{"tier_ignored_models":[]}}`, []string{}},
	} {
		res := httptest.NewRecorder()
		s.saveSettings(res, httptest.NewRequest("POST", "/", strings.NewReader(step.body)))
		if res.Code != 200 || !slices.Equal(cfg.Get().Models.TierIgnoredModels, step.want) {
			t.Fatalf("settings step %s failed: status=%d ignored=%v", step.body, res.Code, cfg.Get().Models.TierIgnoredModels)
		}
		reloaded, err := config.Load(cfg.Path())
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(reloaded.Get().Models.TierIgnoredModels, step.want) {
			t.Fatalf("settings step %s was not persisted", step.body)
		}
	}
}

func TestAgentTierSettingsPartialSaveAndPersistence(t *testing.T) {
	s, cfg := testServer(t)
	for _, body := range []string{
		`{"models":{"tier_agent_filter":false,"tier_agent_allow_models":["custom-coder*"]}}`,
		`{"models":{"variant_levels":[{"suffixes":["high"],"enabled":true}]}}`,
		`{"models":{"tier_ignored_models":["gpt-oss-*"]}}`,
		`{"usage":{"enabled":true}}`,
	} {
		res := httptest.NewRecorder()
		s.saveSettings(res, httptest.NewRequest("POST", "/", strings.NewReader(body)))
		if res.Code != 200 {
			t.Fatalf("settings save failed: status=%d", res.Code)
		}
		reloaded, err := config.Load(cfg.Path())
		if err != nil {
			t.Fatal(err)
		}
		models := reloaded.Get().Models
		if models.TierAgentFilter == nil || *models.TierAgentFilter || !slices.Equal(models.TierAgentAllowModels, []string{"custom-coder*"}) {
			t.Fatal("a partial save lost the filter toggle or manual admissions")
		}
	}
	res := httptest.NewRecorder()
	s.saveSettings(res, httptest.NewRequest("POST", "/", strings.NewReader(`{"models":{"tier_agent_filter":true,"tier_agent_allow_models":[]}}`)))
	if res.Code != 200 || !*cfg.Get().Models.TierAgentFilter || len(cfg.Get().Models.TierAgentAllowModels) != 0 {
		t.Fatal("enabling the filter/clearing manual admissions failed")
	}
}

func TestAutomaticFallbackSettingsPreserveAndDisable(t *testing.T) {
	s, cfg := testServer(t)
	for _, step := range []struct {
		body string
		want bool
	}{
		{`{"models":{"automatic_fallback":true}}`, true},
		{`{"models":{"fast_mode":true}}`, true},
		{`{"usage":{"enabled":true}}`, true},
		{`{"models":{"automatic_fallback":false}}`, false},
	} {
		res := httptest.NewRecorder()
		s.saveSettings(res, httptest.NewRequest("POST", "/", strings.NewReader(step.body)))
		reloaded, err := config.Load(cfg.Path())
		if err != nil {
			t.Fatal(err)
		}
		if res.Code != 200 || reloaded.Get().Models.AutomaticFallback != step.want {
			t.Fatalf("automatic fallback setting was lost: status=%d expected=%t", res.Code, step.want)
		}
	}
}

func TestAutomaticVariantsSettingsPreserveAndDisable(t *testing.T) {
	s, cfg := testServer(t)
	for _, step := range []struct {
		body string
		want bool
	}{
		{`{"models":{"automatic_variants":true}}`, true},
		{`{"models":{"fast_mode":true}}`, true},
		{`{"usage":{"enabled":true}}`, true},
		{`{"models":{"automatic_variants":false}}`, false},
	} {
		res := httptest.NewRecorder()
		s.saveSettings(res, httptest.NewRequest("POST", "/", strings.NewReader(step.body)))
		reloaded, err := config.Load(cfg.Path())
		if err != nil {
			t.Fatal(err)
		}
		if res.Code != 200 || reloaded.Get().Models.AutomaticVariants != step.want {
			t.Fatalf("automatic variants setting was lost: status=%d expected=%t", res.Code, step.want)
		}
	}
}
