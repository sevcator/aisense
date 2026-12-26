package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"aisense/internal/config"
	"aisense/internal/pricing"
)

func TestCombosAreCreatedRenamedAndDeleted(t *testing.T) {
	srv, cfg := testServer(t)
	call := func(method, target, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.SetBasicAuth("admin", "correct-horse")
		res := httptest.NewRecorder()
		srv.Handle(res, req)
		return res
	}
	if res := call(http.MethodPost, "/admin/api/combo", `{"name":"favourite","models":["kimi-k3","glm-5.3"]}`); res.Code != 200 {
		t.Fatalf("create: %d %s", res.Code, res.Body.String())
	}
	if models := cfg.Get().ComboModels("favourite"); strings.Join(models, ",") != "kimi-k3,glm-5.3" {
		t.Fatalf("created combo = %v", models)
	}
	// Toggle one model off and verify ComboModels omits it.
	if res := call(http.MethodPost, "/admin/api/combo/toggle-model", `{"combo":"favourite","model":"kimi-k3","enabled":false}`); res.Code != 200 {
		t.Fatalf("toggle off: %d %s", res.Code, res.Body.String())
	}
	if models := cfg.Get().ComboModels("favourite"); strings.Join(models, ",") != "glm-5.3" {
		t.Fatalf("after disable = %v, want [glm-5.3]", models)
	}
	// Toggle it back on.
	if res := call(http.MethodPost, "/admin/api/combo/toggle-model", `{"combo":"favourite","model":"kimi-k3","enabled":true}`); res.Code != 200 {
		t.Fatalf("toggle on: %d %s", res.Code, res.Body.String())
	}
	if models := cfg.Get().ComboModels("favourite"); strings.Join(models, ",") != "kimi-k3,glm-5.3" {
		t.Fatalf("after re-enable = %v", models)
	}
	// The state the panel loads carries the combos.
	res := call(http.MethodGet, "/admin/api/state", "")
	if !strings.Contains(res.Body.String(), `"combos"`) || !strings.Contains(res.Body.String(), "favourite") {
		t.Fatalf("state = %s", res.Body.String())
	}
	// Saving under a new name renames the combo instead of adding a second one.
	if res := call(http.MethodPost, "/admin/api/combo", `{"name":"daily","models":["glm-5.3"],"original_name":"favourite"}`); res.Code != 200 {
		t.Fatalf("rename: %d %s", res.Code, res.Body.String())
	}
	if combos := cfg.Get().Combos; len(combos) != 1 || combos[0].Name != "daily" {
		t.Fatalf("after rename = %+v", combos)
	}
	// Invalid combos are refused with the reason, and nothing is saved.
	res = call(http.MethodPost, "/admin/api/combo", `{"name":"empty","models":[]}`)
	if res.Code != 400 || !strings.Contains(res.Body.String(), "at least one model") {
		t.Fatalf("invalid: %d %s", res.Code, res.Body.String())
	}
	if len(cfg.Get().Combos) != 1 {
		t.Fatalf("combos = %+v", cfg.Get().Combos)
	}
	if res := call(http.MethodDelete, "/admin/api/combo?name=daily", ""); res.Code != 200 {
		t.Fatalf("delete: %d %s", res.Code, res.Body.String())
	}
	if len(cfg.Get().Combos) != 0 {
		t.Fatalf("after delete = %+v", cfg.Get().Combos)
	}
	if res := call(http.MethodDelete, "/admin/api/combo?name=daily", ""); res.Code != http.StatusNotFound {
		t.Fatalf("delete missing: %d %s", res.Code, res.Body.String())
	}
}

func TestAutoRefreshCombosPreservesDisabledModels(t *testing.T) {
	srv, cfg := testServer(t)
	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("model,input_per_1m,output_per_1m,score\nclaude-opus-4.6,15,75,82\ngemini-3-flash,0.1,0.4,73\nglm-5.3,1,3,65\n"))
	}))
	defer feed.Close()

	pm := pricing.New(filepath.Join(t.TempDir(), "tier-pricing.json"))
	pm.Sources = func() []string { return []string{feed.URL} }
	srv.Pricing = pm

	if err := cfg.Update(func(c *config.Config) error {
		filter := false
		c.Models.TierAgentFilter = &filter
		c.Upstreams = []*config.Upstream{{
			ID: "up", Enabled: true, BaseURL: "https://example.invalid/v1", AuthMode: "none",
			Models: []string{"claude-opus-4.6", "gemini-3-flash", "glm-5.3"},
		}}
		c.Combos = []*config.ModelCombo{
			{
				Name:             "smart-cheap",
				Models:           []string{"glm-5.3"},
				DisabledModels:   []string{"glm-5.3"},
				AutoRefreshTier:  "auto-cheap",
				AutoRefreshLimit: 3,
			},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/admin/api/combos/refresh", strings.NewReader(`{"refresh_catalog":true}`))
	req.SetBasicAuth("admin", "correct-horse")
	res := httptest.NewRecorder()
	srv.Handle(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("refresh combos: %d %s", res.Code, res.Body.String())
	}
	var out struct {
		OK      bool `json:"ok"`
		Updated int  `json:"updated"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &out); err != nil || !out.OK || out.Updated != 1 {
		t.Fatalf("unexpected refresh response: %s", res.Body.String())
	}
	combo := cfg.Get().Combos[0]
	if len(combo.Models) != 3 || combo.Models[0] != "gemini-3-flash" {
		t.Fatalf("refreshed combo models = %v, want gemini-3-flash first", combo.Models)
	}
	if combo.LastRefreshedAt.IsZero() {
		t.Fatal("LastRefreshedAt was not set")
	}
	// Disabled model stays disabled even after refresh!
	enabled := cfg.Get().ComboModels("smart-cheap")
	if strings.Contains(strings.Join(enabled, ","), "glm-5.3") {
		t.Fatalf("disabled model glm-5.3 leaked into enabled ComboModels: %v", enabled)
	}
}
