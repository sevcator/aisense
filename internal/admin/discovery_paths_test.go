package admin

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"aisense/internal/config"
)

func TestAlternateAPIRoots(t *testing.T) {
	cases := []struct {
		base     string
		notFound bool
		want     string
	}{
		{"https://openrouter.ai/api", true, "https://openrouter.ai/api/v1"},
		{"https://openrouter.ai/api", false, "https://openrouter.ai/api/v1"},
		{"https://openrouter.ai/api/v1", true, ""},
		{"https://generativelanguage.googleapis.com/v1beta", false, "https://generativelanguage.googleapis.com/v1beta/openai"},
		{"https://api.commandcode.ai", true, "https://api.commandcode.ai/provider/v1"},
		{"https://api.commandcode.ai/v1", true, "https://api.commandcode.ai/provider/v1"},
		{"https://api.deepseek.com/anthropic/v1", true, "https://api.deepseek.com/v1"},
		{"https://api.example.com/anthropic", true, "https://api.example.com/v1"},
		{"https://api.example.com/api/anthropic", true, "https://api.example.com/api/v1"},
		{"https://api.example.com/v5", true, "https://api.example.com/v1"},
		{"https://api.example.com/v1beta", true, "https://api.example.com/v1"},
		{"https://api.example.com/v5", false, ""},
		{"https://api.example.com/gateway", true, "https://api.example.com/gateway/v1"},
		{"https://api.example.com/gateway/chat/completions", true, "https://api.example.com/gateway/v1"},
		{"https://api.example.com/v1", true, ""},
		{"https://api.example.com/v1/chat/completions", true, ""},
		{"https://api.example.com", true, ""},
	}
	for _, tc := range cases {
		if got := strings.Join(alternateAPIRoots(tc.base, tc.notFound), ","); got != tc.want {
			t.Errorf("alternateAPIRoots(%q, %v) = %q, want %q", tc.base, tc.notFound, got, tc.want)
		}
	}
}

// pathAPI serves a catalog and a recognizable chat schema only under root.
func pathAPI(t *testing.T, root string, extra map[string]func(http.ResponseWriter)) (*httptest.Server, *sync.Map) {
	t.Helper()
	var seen sync.Map
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.URL.Path, true)
		if handle := extra[r.URL.Path]; handle != nil {
			handle(w)
			return
		}
		switch r.URL.Path {
		case root + "/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"routed-model"}]}`))
		case root + "/chat/completions":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"messages must be an array"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(api.Close)
	return api, &seen
}

func discoveryConfig(t *testing.T, ups ...*config.Upstream) (*Server, *config.Manager) {
	t.Helper()
	srv, cfg := testServer(t)
	if err := cfg.Update(func(c *config.Config) error {
		c.Upstreams = ups
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return srv, cfg
}

func TestDiscoveryAddsMissingAPIVersion(t *testing.T) {
	api, _ := pathAPI(t, "/api/v1", nil)
	srv, cfg := discoveryConfig(t, &config.Upstream{ID: "up", Type: "auto", BaseURL: api.URL + "/api", APIKeys: []string{"key"}, Models: []string{"*"}, Enabled: true})
	summary, err := srv.refreshUpstreamModels(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	up := cfg.Get().Upstreams[0]
	if up.BaseURL != api.URL+"/api/v1" || up.ModelsRefreshError != "" || strings.Join(up.Models, ",") != "routed-model" {
		t.Fatalf("base=%q error=%q models=%v", up.BaseURL, up.ModelsRefreshError, up.Models)
	}
	if got := summary.Results[0]["path_change"]; got != "/api → /api/v1" {
		t.Fatalf("path change = %#v", got)
	}
}

func TestDiscoveryReplacesAnthropicOnlyRoot(t *testing.T) {
	// Like DeepSeek's /anthropic path: Messages answers with an unrecognized
	// 422, and nothing there lists models.
	api, _ := pathAPI(t, "/v1", map[string]func(http.ResponseWriter){
		"/anthropic/v1/messages": func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"error":{"message":"Failed to deserialize the JSON body: model: invalid type: null, expected a string"}}`))
		},
	})
	srv, cfg := discoveryConfig(t, &config.Upstream{ID: "up", Type: "auto", BaseURL: api.URL + "/anthropic/v1", APIKeys: []string{"key"}, Models: []string{"*"}, Enabled: true})
	if _, err := srv.refreshUpstreamModels(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if up := cfg.Get().Upstreams[0]; up.BaseURL != api.URL+"/v1" || up.ModelsRefreshError != "" {
		t.Fatalf("base=%q error=%q", up.BaseURL, up.ModelsRefreshError)
	}
}

func TestDiscoveryKeepsRootThatServesInference(t *testing.T) {
	// The configured root answers chat with a recognizable schema error, so a
	// missing catalog there is not a wrong path.
	api, seen := pathAPI(t, "/custom/v1", map[string]func(http.ResponseWriter){
		"/custom/chat/completions": func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"messages is required"}}`))
		},
	})
	srv, cfg := discoveryConfig(t, &config.Upstream{ID: "up", Type: "auto", BaseURL: api.URL + "/custom", APIKeys: []string{"key"}, Models: []string{"cfg-model"}, Enabled: true})
	if _, err := srv.refreshUpstreamModels(context.Background(), nil); err == nil {
		t.Fatal("expected discovery failure")
	}
	if up := cfg.Get().Upstreams[0]; up.BaseURL != api.URL+"/custom" || up.ModelsRefreshError == "" {
		t.Fatalf("base=%q error=%q", up.BaseURL, up.ModelsRefreshError)
	}
	if _, tried := seen.Load("/custom/v1/models"); tried {
		t.Fatal("an alternate root was tried although the configured root serves inference")
	}
}

func TestDiscoveryKeepsRootWithoutAutoFix(t *testing.T) {
	// Auto-route-only sweeps discover without fixes.
	api, _ := pathAPI(t, "/api/v1", nil)
	up := &config.Upstream{ID: "up", Type: "auto", BaseURL: api.URL + "/api", APIKeys: []string{"key"}, Models: []string{"*"}, Enabled: true}
	res := discoverUpstreamModels(context.Background(), up, config.ModelDiscoveryCfg{})
	if res.err == nil || res.selectedBase != api.URL+"/api" || res.pathChange != "" {
		t.Fatalf("err=%v base=%q change=%q", res.err, res.selectedBase, res.pathChange)
	}
}

func TestDiscoveryKeepsRootWhenAlternateListsNothing(t *testing.T) {
	api, _ := pathAPI(t, "/elsewhere", nil)
	srv, cfg := discoveryConfig(t, &config.Upstream{ID: "up", Type: "auto", BaseURL: api.URL + "/api", APIKeys: []string{"key"}, Models: []string{"kept"}, Enabled: true})
	_, _ = srv.refreshUpstreamModels(context.Background(), nil)
	up := cfg.Get().Upstreams[0]
	if up.BaseURL != api.URL+"/api" || up.ModelsRefreshError == "" || strings.Join(up.Models, ",") != "kept" {
		t.Fatalf("base=%q error=%q models=%v", up.BaseURL, up.ModelsRefreshError, up.Models)
	}
}

func TestCatalogRefreshErrorOnlyFlagsRealFailures(t *testing.T) {
	wildcard := &config.Upstream{Models: []string{"*"}}
	wildcardPlus := &config.Upstream{Models: []string{"*", "gpt-4o"}}
	withCatalog := &config.Upstream{Models: []string{"gpt-4o", "gpt-4o-mini"}}
	noCatalog := &config.Upstream{Models: []string{}}

	cases := []struct {
		name string
		up   *config.Upstream
		err  error
		want string
	}{
		{"wildcard any error", wildcard, errors.New("no key returned a valid model list: HTTP 401"), ""},
		{"wildcard among others", wildcardPlus, errors.New("no key returned a valid model list: HTTP 404"), ""},
		{"catalog + transient 429", withCatalog, errors.New("no key returned a valid model list: HTTP 429"), ""},
		{"catalog + transport failure", withCatalog, errors.New("no key returned a valid model list: models request transport failure"), ""},
		{"catalog + persistent 401", withCatalog, errors.New("no key returned a valid model list: HTTP 401"), "no key returned a valid model list: HTTP 401"},
		{"catalog + persistent 404", withCatalog, errors.New("no key returned a valid model list: HTTP 404"), "no key returned a valid model list: HTTP 404"},
		{"no catalog + transient", noCatalog, errors.New("no key returned a valid model list: HTTP 503"), "no key returned a valid model list: HTTP 503"},
		{"no error", withCatalog, nil, ""},
	}
	for _, tc := range cases {
		if got := catalogRefreshError(tc.up, tc.err); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestDiscoveryFailureLeavesNoFlagOnWildcardUpstream(t *testing.T) {
	// A wildcard upstream whose /models endpoint fails must not be flagged
	// "discovery failed": it routes every model without a catalog.
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"nope"}`)
	}))
	defer dead.Close()
	srv, cfg := discoveryConfig(t,
		&config.Upstream{ID: "wild", Type: "openai", BaseURL: dead.URL, APIKeys: []string{"k"}, Models: []string{"*"}, Enabled: true},
		&config.Upstream{ID: "catalog", Type: "openai", BaseURL: dead.URL + "/other", APIKeys: []string{"k"}, Models: []string{"gpt-4o"}, Enabled: true},
	)
	if _, err := srv.refreshUpstreamModels(context.Background(), nil); err == nil {
		t.Fatal("expected discovery to report failures")
	}
	for _, up := range cfg.Get().Upstreams {
		switch up.ID {
		case "wild":
			if up.ModelsRefreshError != "" {
				t.Fatalf("wildcard upstream flagged: %q", up.ModelsRefreshError)
			}
		case "catalog":
			if up.ModelsRefreshError == "" {
				t.Fatal("non-wildcard upstream with a persistent 401 should be flagged")
			}
		}
	}
}

func TestDiscoveryPathChangeConsolidatesExactDuplicate(t *testing.T) {
	// A corrected root equal to another row's endpoint follows the config's
	// duplicate rule: one row keeps its settings and gains the other's keys.
	api, _ := pathAPI(t, "/api/v1", nil)
	srv, cfg := discoveryConfig(t,
		&config.Upstream{ID: "right", Type: "auto", BaseURL: api.URL + "/api/v1", APIKeys: []string{"two"}, Models: []string{"*"}, Enabled: true, KeyBlockedModels: map[string][]string{config.KeyFingerprint("two"): {"blocked-two"}}},
		&config.Upstream{ID: "wrong", Type: "auto", BaseURL: api.URL + "/api", APIKeys: []string{"one"}, Models: []string{"*"}, Enabled: true, KeyBlockedModels: map[string][]string{config.KeyFingerprint("one"): {"blocked-one"}}},
	)
	if _, err := srv.refreshUpstreamModels(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	ups := cfg.Get().Upstreams
	if len(ups) != 1 || ups[0].ID != "right" || ups[0].BaseURL != api.URL+"/api/v1" {
		t.Fatalf("rows = %d, first = %+v", len(ups), ups[0])
	}
	if got := strings.Join(ups[0].APIKeys, ","); got != "two,one" {
		t.Fatalf("keys = %q", got)
	}
	if len(ups[0].KeyBlockedModels[config.KeyFingerprint("one")]) != 1 || len(ups[0].KeyBlockedModels[config.KeyFingerprint("two")]) != 1 {
		t.Fatalf("per-key blocks lost: %v", ups[0].KeyBlockedModels)
	}
}
