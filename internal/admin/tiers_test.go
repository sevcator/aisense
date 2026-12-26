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

func TestTierCatalogEndpointAndConfigurableSources(t *testing.T) {
	srv, cfg := testServer(t)
	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("model,input_per_1m,output_per_1m,free\nclaude-opus-4.6,15,75,false\nglm-4.5-free,0,0,true\n"))
	}))
	defer feed.Close()

	pm := pricing.New(filepath.Join(t.TempDir(), "tier-pricing.json"))
	pm.Sources = func() []string { return cfg.Get().TierPricing.Sources }
	srv.Pricing = pm

	if err := cfg.Update(func(c *config.Config) error {
		filter := false
		c.Models.TierAgentFilter = &filter
		c.Upstreams = []*config.Upstream{{
			ID: "up", Enabled: true, BaseURL: "https://example.invalid/v1", AuthMode: "none",
			Models: []string{"claude-opus-4.6", "glm-4.5-free", "deepseek/deepseek-r1:free"},
		}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	adminReq := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.SetBasicAuth("admin", "correct-horse")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		res := httptest.NewRecorder()
		srv.Handle(res, req)
		return res
	}

	// Save configurable custom tier source via settings.
	saveRes := adminReq(http.MethodPost, "/admin/api/settings", `{"tier_pricing":{"enabled":true,"refresh_interval_minutes":30,"sources":["`+feed.URL+`"]}}`)
	if saveRes.Code != http.StatusOK {
		t.Fatalf("save tier_pricing = %d: %s", saveRes.Code, saveRes.Body.String())
	}
	if got := cfg.Get().TierPricing.Sources; len(got) != 1 || got[0] != feed.URL {
		t.Fatalf("saved tier sources = %v, want [%s]", got, feed.URL)
	}

	// Refresh catalog from the custom CSV source.
	refRes := adminReq(http.MethodPost, "/admin/api/tiers/refresh", `{}`)
	if refRes.Code != http.StatusOK {
		t.Fatalf("refresh tier catalog = %d: %s", refRes.Code, refRes.Body.String())
	}

	// View JSON catalog including auto-best, auto-cheap, and free tiers.
	catRes := adminReq(http.MethodGet, "/admin/api/tiers/catalog", "")
	if catRes.Code != http.StatusOK {
		t.Fatalf("GET /tiers/catalog = %d: %s", catRes.Code, catRes.Body.String())
	}
	var payload struct {
		PublicCatalog []pricing.CatalogRow            `json:"public_catalog"`
		Tiers         map[string][]pricing.CatalogRow `json:"tiers"`
	}
	if err := json.Unmarshal(catRes.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.PublicCatalog) < 2 {
		t.Fatalf("public_catalog too small: %+v", payload.PublicCatalog)
	}
	if len(payload.Tiers["auto-best"]) == 0 || payload.Tiers["auto-best"][0].Model != "claude-opus-4.6" {
		t.Fatalf("auto-best tier = %+v, want claude-opus-4.6 first", payload.Tiers["auto-best"])
	}
	if len(payload.Tiers["auto-cheap"]) == 0 || payload.Tiers["auto-cheap"][0].Model == "claude-opus-4.6" {
		t.Fatalf("auto-cheap tier = %+v, expected most cost-effective first", payload.Tiers["auto-cheap"])
	}
	if len(payload.Tiers["free"]) != 2 {
		t.Fatalf("free tier = %+v, want 2 free models", payload.Tiers["free"])
	}

	// Popular export formats work for public and tier scopes.
	for _, format := range []string{"json", "litellm", "openrouter", "csv", "tsv", "markdown", "text"} {
		res := adminReq(http.MethodGet, "/admin/api/tiers/catalog?scope=public&format="+format, "")
		if res.Code != http.StatusOK || res.Body.Len() == 0 {
			t.Fatalf("format %q failed: status=%d body=%s", format, res.Code, res.Body.String())
		}
	}
}
