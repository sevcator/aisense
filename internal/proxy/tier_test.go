package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"aisense/internal/config"
	"aisense/internal/store"
)

// tierUpstream records the model names it was asked to serve.
func tierUpstream(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		seen = append(seen, body.Model)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	return up, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

func tierGateway(t *testing.T, baseURL string, models []string) *Proxy {
	t.Helper()
	dir := t.TempDir()
	manager, err := config.Load(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Update(func(c *config.Config) error {
		// Synthetic names in ordering/transport fixtures are not agent profiles.
		// Admission-policy tests explicitly turn the strict filter back on.
		filter := false
		c.Models.TierAgentFilter = &filter

		// Existing fixtures exercise the retained cached-first compatibility
		// policy; measured-first/default-policy tests opt into the new strategy.

		c.APIKeys = []*config.APIKey{{ID: "client", Key: "gateway", Enabled: true}}
		c.Upstreams = []*config.Upstream{{
			ID: "up", Enabled: true, Priority: 1, Type: "openai",
			BaseURL: baseURL, Models: models, AuthMode: "none",
		}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	usage, err := store.New(filepath.Join(dir, "usage.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { usage.Close() })
	return New(manager, usage)
}

func tierRequest(p *Proxy, model string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"`+model+`","messages":[]}`))
	req.Header.Set("Authorization", "Bearer gateway")
	res := httptest.NewRecorder()
	p.ServeOpenAI(res, req)
	return res
}

func TestBestAndShitTiersRouteByPriceHeuristic(t *testing.T) {
	up, received := tierUpstream(t)
	defer up.Close()
	models := []string{
		"gpt-5.6", "claude-opus-4.6", "glm-5.3-flash", "minimax-m2.7-highspeed",
		"minimax-m2.1-highspeed", "free", "text-embedding-v3",
	}
	p := tierGateway(t, up.URL, models)

	res := tierRequest(p, "auto-best")
	if res.Code != http.StatusOK {
		t.Fatalf("best status = %d body=%s", res.Code, res.Body.String())
	}
	got := received()
	// The claude-opus-4.6 synonym family leads its route list with the forced
	// "-thinking" spelling, exactly as a direct request for the base name does.
	if len(got) != 1 || !strings.HasPrefix(got[0], "claude-opus-4.6") {
		t.Fatalf("best served %v, want the claude-opus-4.6 family", got)
	}

	// Ranking without history: a warm cache intentionally takes precedence
	// over the price ranking, even when switching between best and shit.
	p = tierGateway(t, up.URL, models)
	res = tierRequest(p, "auto-cheap")
	if res.Code != http.StatusOK {
		t.Fatalf("shit status = %d body=%s", res.Code, res.Body.String())
	}
	got = received()
	if len(got) != 2 || got[1] != "minimax-m2.1-highspeed" {
		t.Fatalf("shit served %v, want minimax-m2.1-highspeed second", got)
	}
}

func TestTierFallsOverToNextModelWhenFirstUnavailable(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		seen = append(seen, body.Model)
		mu.Unlock()
		// The most premium family answers 404 model-not-found under every
		// spelling (the forced "-thinking"/"opus4.6" synonyms lead), so the
		// walk must continue with the next one.
		if strings.Contains(body.Model, "opus") {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"model not found"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer up.Close()
	p := tierGateway(t, up.URL, []string{"claude-opus-4.6", "gpt-5.6", "glm-5.3-flash"})

	res := tierRequest(p, "auto-best")
	if res.Code != http.StatusOK {
		t.Fatalf("best status = %d body=%s", res.Code, res.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) < 2 || seen[len(seen)-1] != "gpt-5.6" {
		t.Fatalf("tier walk served %v, want failover past the claude family to gpt-5.6", seen)
	}
	for _, served := range seen[:len(seen)-1] {
		if !strings.Contains(served, "opus") {
			t.Fatalf("unexpected pre-failover route %q in %v", served, seen)
		}
	}
}

func TestJunkModelRequestsAnswer404(t *testing.T) {
	up, received := tierUpstream(t)
	defer up.Close()
	p := tierGateway(t, up.URL, []string{"free", "free-model", "glm-5.3"})

	for _, model := range []string{"free-model", "step-router-v1"} {
		res := tierRequest(p, model)
		if res.Code != http.StatusNotFound {
			t.Fatalf("model %q status = %d, want 404", model, res.Code)
		}
	}
	// "free" is a built-in tier; with no free models configured it answers 503
	// without forwarding the placeholder "free" name upstream.
	for _, model := range []string{"free", "FREE"} {
		res := tierRequest(p, model)
		if res.Code != http.StatusServiceUnavailable {
			t.Fatalf("empty free tier %q status = %d, want 503", model, res.Code)
		}
	}
	if got := received(); len(got) != 0 {
		t.Fatalf("junk/empty-tier models reached the upstream: %v", got)
	}
	// A real model on the same upstream still routes.
	if res := tierRequest(p, "glm-5.3"); res.Code != http.StatusOK {
		t.Fatalf("glm-5.3 status = %d", res.Code)
	}
}

func TestModelListIncludesTiersAndExcludesJunk(t *testing.T) {
	up, _ := tierUpstream(t)
	defer up.Close()
	p := tierGateway(t, up.URL, []string{"claude-opus-4.6", "glm-5.3-flash", "free", "text-embedding-v3"})

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer gateway")
	res := httptest.NewRecorder()
	p.ServeOpenAI(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("models status = %d", res.Code)
	}
	var body struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, item := range body.Data {
		ids[item.ID] = true
	}
	if !ids["auto-best"] || !ids["auto-cheap"] {
		t.Fatalf("tier names missing from model list: %v", ids)
	}
	for _, junk := range []string{"free", "text-embedding-v3"} {
		if ids[junk] {
			t.Fatalf("junk model %q listed", junk)
		}
	}
	if !ids["claude-opus-4.6"] || !ids["glm-5.3-flash"] {
		t.Fatalf("real models missing from list: %v", ids)
	}
}

func TestTierRetrieveEndpoint(t *testing.T) {
	up, _ := tierUpstream(t)
	defer up.Close()
	p := tierGateway(t, up.URL, []string{"claude-opus-4.6"})

	req := httptest.NewRequest(http.MethodGet, "/v1/models/auto-best", nil)
	req.Header.Set("Authorization", "Bearer gateway")
	res := httptest.NewRecorder()
	p.ServeOpenAI(res, req)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"id":"auto-best"`) {
		t.Fatalf("retrieve auto-best = %d %s", res.Code, res.Body.String())
	}
}

func TestFreeTierListsAndRoutesAllFreeModels(t *testing.T) {
	up, received := tierUpstream(t)
	defer up.Close()
	models := []string{"claude-opus-4.6", "deepseek/deepseek-r1:free", "glm-4.5-free"}
	p := tierGateway(t, up.URL, models)

	// /v1/models advertises auto-best, auto-cheap, and free.
	listReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	listReq.Header.Set("Authorization", "Bearer gateway")
	listRes := httptest.NewRecorder()
	p.ServeOpenAI(listRes, listReq)
	if listRes.Code != http.StatusOK {
		t.Fatalf("models list = %d", listRes.Code)
	}
	var listBody struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(listRes.Body.Bytes(), &listBody); err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, item := range listBody.Data {
		ids[item.ID] = true
	}
	for _, tier := range []string{"auto-best", "auto-cheap", "free"} {
		if !ids[tier] {
			t.Fatalf("tier %q missing from /v1/models: %v", tier, ids)
		}
	}

	// Requesting model "free" routes to a free model, never paid claude-opus-4.6.
	res := tierRequest(p, "free")
	if res.Code != http.StatusOK {
		t.Fatalf("free tier status = %d body=%s", res.Code, res.Body.String())
	}
	got := received()
	if len(got) != 1 || strings.Contains(got[0], "opus") {
		t.Fatalf("free tier routed to %v, expected a free model", got)
	}
}
