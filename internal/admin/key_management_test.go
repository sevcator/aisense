package admin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aisense/internal/config"
)

const testManagementToken = "aisense_mgmt_test-token"

type keyManagementTestProxyStub struct {
	operation string
	key       string
	upstream  *config.Upstream
	body      []byte
}

func (p *keyManagementTestProxyStub) UsedModels() []string { return nil }

func (p *keyManagementTestProxyStub) CachedUpstreams() []CachedRouteEntry { return nil }

func (p *keyManagementTestProxyStub) TestRequest(_ context.Context, up *config.Upstream, key, operation string, body []byte) (*http.Response, error) {
	p.operation, p.key, p.upstream, p.body = operation, key, up, append([]byte(nil), body...)
	response := `{"data":[{"id":"model-a"}]}`
	if operation == "chat/completions" || operation == "messages" {
		var request struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(body, &request); err != nil || len(request.Messages) == 0 {
			return nil, io.ErrUnexpectedEOF
		}
		const challengePrefix = "Reply with exactly this string and nothing else: "
		challenge := strings.TrimPrefix(request.Messages[0].Content, challengePrefix)
		if request.Messages[0].Content == challenge {
			return nil, io.ErrUnexpectedEOF
		}
		if operation == "messages" {
			response = `{"type":"message","stop_reason":"end_turn","content":[{"type":"text","text":` + mustJSONString(challenge) + `}]}`
		} else {
			response = `{"object":"chat.completion","choices":[{"finish_reason":"stop","message":{"content":` + mustJSONString(challenge) + `}}]}`
		}
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(response)),
	}, nil
}

func mustJSONString(value string) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

func setKeyManagementConfig(t *testing.T, cfg *config.Manager, permissions config.KeyManagementPermissions, ups ...*config.Upstream) {
	t.Helper()
	if err := cfg.Update(func(c *config.Config) error {
		c.Server.Admin.KeyManagementToken = testManagementToken
		c.Server.Admin.KeyManagementPermissions = permissions
		c.Upstreams = ups
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func keyManagementRequest(s *Server, method, path, body, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://integration.example")
	}
	res := httptest.NewRecorder()
	s.Handle(res, req)
	return res
}

func TestKeyManagementAPIScopesAndProviderKeys(t *testing.T) {
	srv, cfg := testServer(t)
	up := &config.Upstream{
		ID: "provider-one", Name: "Provider One", Type: "openai",
		BaseURL: "https://url-user:url-password@example.test/v1?api_key=url-secret",
		Models:  []string{"model-a"}, APIKeys: []string{"stored-provider-key"},
		Enabled: true, AuthMode: "swap",
	}
	perms := config.KeyManagementPermissions{AddAPIKeys: true, TestAPIKeys: true}
	setKeyManagementConfig(t, cfg, perms, up)
	testProxy := &keyManagementTestProxyStub{}
	srv.Proxy = testProxy

	if got := keyManagementRequest(srv, http.MethodGet, "/api/v1/providers", "", "").Code; got != http.StatusUnauthorized {
		t.Fatalf("missing token status = %d, want 401", got)
	}
	if got := keyManagementRequest(srv, http.MethodGet, "/admin/api/state", "", testManagementToken).Code; got != http.StatusUnauthorized {
		t.Fatalf("management token accessed admin API: %d", got)
	}
	if got := keyManagementRequest(srv, http.MethodGet, "/api/v1/providers", "", testManagementToken).Code; got != http.StatusForbidden {
		t.Fatalf("providers without view permission status = %d, want 403", got)
	}

	add := keyManagementRequest(srv, http.MethodPost, "/api/v1/providers/provider-one/keys", `{"keys":["new-provider-key"]}`, testManagementToken)
	if add.Code != http.StatusOK || strings.Contains(add.Body.String(), "new-provider-key") {
		t.Fatalf("add key response = %d %s", add.Code, add.Body.String())
	}
	if !strings.Contains(add.Body.String(), `"added":1`) || len(cfg.Get().Upstreams[0].APIKeys) != 2 {
		t.Fatalf("key was not added: response=%s keys=%v", add.Body.String(), cfg.Get().Upstreams[0].APIKeys)
	}
	if got := keyManagementRequest(srv, http.MethodGet, "/api/v1/providers/provider-one/keys", "", testManagementToken).Code; got != http.StatusForbidden {
		t.Fatalf("keys without view permission status = %d, want 403", got)
	}

	perms.ViewAPIProviders = true
	if err := cfg.Update(func(c *config.Config) error {
		c.Server.Admin.KeyManagementPermissions = perms
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	providers := keyManagementRequest(srv, http.MethodGet, "/api/v1/providers", "", testManagementToken)
	for _, secret := range []string{"url-user", "url-password", "url-secret", "stored-provider-key", "new-provider-key"} {
		if strings.Contains(providers.Body.String(), secret) {
			t.Fatalf("provider listing leaked %q: %s", secret, providers.Body.String())
		}
	}
	if providers.Code != http.StatusOK || !strings.Contains(providers.Body.String(), `"api_key_count":2`) {
		t.Fatalf("providers response = %d %s", providers.Code, providers.Body.String())
	}

	perms.ViewAPIKeys = true
	if err := cfg.Update(func(c *config.Config) error {
		c.Server.Admin.KeyManagementPermissions = perms
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	keyList := keyManagementRequest(srv, http.MethodGet, "/api/v1/providers/provider-one/keys", "", testManagementToken)
	if keyList.Code != http.StatusOK || !strings.Contains(keyList.Body.String(), "stored-provider-key") || !strings.Contains(keyList.Body.String(), "new-provider-key") {
		t.Fatalf("key list response = %d %s", keyList.Code, keyList.Body.String())
	}

	test := keyManagementRequest(srv, http.MethodPost, "/api/v1/providers/provider-one/test", `{"key":"uncommitted-test-key","model":"model-a","confirm":true}`, testManagementToken)
	if test.Code != http.StatusOK || !strings.Contains(test.Body.String(), `"status":"valid"`) || strings.Contains(test.Body.String(), "uncommitted-test-key") {
		t.Fatalf("model test response = %d %s", test.Code, test.Body.String())
	}
	if testProxy.operation != "chat/completions" || testProxy.key != "uncommitted-test-key" || testProxy.upstream.AuthMode != "swap" {
		t.Fatalf("test request was not scoped to the selected key: operation=%q key=%q upstream=%#v", testProxy.operation, testProxy.key, testProxy.upstream)
	}
	if len(cfg.Get().Upstreams[0].APIKeys) != 2 {
		t.Fatal("test-only key was persisted")
	}
	catalog := keyManagementRequest(srv, http.MethodPost, "/api/v1/providers/provider-one/test", `{"key":"catalog-test-key","protocol":"anthropic"}`, testManagementToken)
	if catalog.Code != http.StatusOK || !strings.Contains(catalog.Body.String(), `"status":"valid"`) || testProxy.operation != "models" || testProxy.upstream.Type != "anthropic" {
		t.Fatalf("catalog test response = %d %s; operation=%q provider type=%q", catalog.Code, catalog.Body.String(), testProxy.operation, testProxy.upstream.Type)
	}
	if noConfirm := keyManagementRequest(srv, http.MethodPost, "/api/v1/providers/provider-one/test", `{"key":"test-key","model":"model-a"}`, testManagementToken); noConfirm.Code != http.StatusBadRequest {
		t.Fatalf("model test without confirm status = %d", noConfirm.Code)
	}

	if got := keyManagementRequest(srv, http.MethodDelete, "/api/v1/providers/provider-one/keys", `{"key":"new-provider-key"}`, testManagementToken).Code; got != http.StatusForbidden {
		t.Fatalf("delete without permission status = %d, want 403", got)
	}
	perms.DeleteAPIKeys = true
	if err := cfg.Update(func(c *config.Config) error {
		c.Server.Admin.KeyManagementPermissions = perms
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	deleted := keyManagementRequest(srv, http.MethodDelete, "/api/v1/providers/provider-one/keys", `{"key":"new-provider-key"}`, testManagementToken)
	if deleted.Code != http.StatusOK || len(cfg.Get().Upstreams[0].APIKeys) != 1 || cfg.Get().Upstreams[0].APIKeys[0] != "stored-provider-key" {
		t.Fatalf("delete result = %d %s; keys=%v", deleted.Code, deleted.Body.String(), cfg.Get().Upstreams[0].APIKeys)
	}
}

func TestKeyManagementCanCreateProvidersWithoutBypassingKeyPermission(t *testing.T) {
	srv, cfg := testServer(t)
	perms := config.KeyManagementPermissions{CreateAPIProviders: true}
	setKeyManagementConfig(t, cfg, perms)

	body := `{"base_url":"https://new-provider.example/v1","name":"New Provider","type":"openai","models":["model-a"]}`
	created := keyManagementRequest(srv, http.MethodPost, "/api/v1/providers", body, testManagementToken)
	if created.Code != http.StatusCreated {
		t.Fatalf("create provider status = %d: %s", created.Code, created.Body.String())
	}
	var response struct {
		Provider config.Upstream `json:"provider"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Provider.ID == "" || response.Provider.BaseURL != "https://new-provider.example/v1" ||
		response.Provider.Name != "New Provider" || response.Provider.AuthMode != "none" ||
		len(response.Provider.APIKeys) != 0 {
		t.Fatalf("created provider = %#v", response.Provider)
	}
	if len(cfg.Get().Upstreams) != 1 || cfg.Get().Upstreams[0].ID != response.Provider.ID {
		t.Fatalf("provider was not persisted: %#v", cfg.Get().Upstreams)
	}
	if addKey := keyManagementRequest(srv, http.MethodPost, "/api/v1/providers/"+response.Provider.ID+"/keys", `{"key":"provider-key"}`, testManagementToken); addKey.Code != http.StatusForbidden {
		t.Fatalf("provider creation permission bypassed add-key permission: %d %s", addKey.Code, addKey.Body.String())
	}
	if createWithKey := keyManagementRequest(srv, http.MethodPost, "/api/v1/providers", `{"base_url":"https://another.example/v1","api_keys":["not-allowed"]}`, testManagementToken); createWithKey.Code != http.StatusBadRequest {
		t.Fatalf("create provider accepted inline keys: %d %s", createWithKey.Code, createWithKey.Body.String())
	}
	if duplicate := keyManagementRequest(srv, http.MethodPost, "/api/v1/providers", body, testManagementToken); duplicate.Code != http.StatusConflict {
		t.Fatalf("duplicate provider status = %d, want 409", duplicate.Code)
	}
	if invalid := keyManagementRequest(srv, http.MethodPost, "/api/v1/providers", `{"base_url":"https://user:secret@host.example/v1"}`, testManagementToken); invalid.Code != http.StatusBadRequest {
		t.Fatalf("credentialed base URL status = %d, want 400", invalid.Code)
	}

	perms.AddAPIKeys = true
	if err := cfg.Update(func(c *config.Config) error {
		c.Server.Admin.KeyManagementPermissions = perms
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	added := keyManagementRequest(srv, http.MethodPost, "/api/v1/providers/"+response.Provider.ID+"/keys", `{"key":"provider-key"}`, testManagementToken)
	if added.Code != http.StatusOK || len(cfg.Get().Upstreams[0].APIKeys) != 1 || cfg.Get().Upstreams[0].APIKeys[0] != "provider-key" {
		t.Fatalf("add key after provider creation = %d %s; keys=%v", added.Code, added.Body.String(), cfg.Get().Upstreams[0].APIKeys)
	}
	// The first key must turn the keyless provider into a swapping upstream:
	// otherwise the key sits in the pool, is never sent, and the provider stays
	// invisible because ModelsVisible() rejects swap with an empty pool.
	if mode := cfg.Get().Upstreams[0].AuthMode; mode != "swap" {
		t.Fatalf("auth mode after first key = %q, want swap", mode)
	}
	// Removing the last key returns it to a keyless endpoint, not an invisible
	// swap provider with an empty pool.
	perms.DeleteAPIKeys = true
	if err := cfg.Update(func(c *config.Config) error {
		c.Server.Admin.KeyManagementPermissions = perms
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	deleted := keyManagementRequest(srv, http.MethodDelete, "/api/v1/providers/"+response.Provider.ID+"/keys", `{"key":"provider-key"}`, testManagementToken)
	if deleted.Code != http.StatusOK || len(cfg.Get().Upstreams[0].APIKeys) != 0 {
		t.Fatalf("delete last key = %d %s; keys=%v", deleted.Code, deleted.Body.String(), cfg.Get().Upstreams[0].APIKeys)
	}
	if mode := cfg.Get().Upstreams[0].AuthMode; mode != "none" {
		t.Fatalf("auth mode after last key removed = %q, want none", mode)
	}
}

func TestKeyManagementDeletesProvidersWithPermission(t *testing.T) {
	srv, cfg := testServer(t)
	perms := config.KeyManagementPermissions{CreateAPIProviders: true, DeleteAPIProviders: true, AddAPIKeys: true, ViewAPIProviders: true}
	setKeyManagementConfig(t, cfg, perms)

	created := keyManagementRequest(srv, http.MethodPost, "/api/v1/providers", `{"base_url":"https://retire-me.example/v1"}`, testManagementToken)
	if created.Code != http.StatusCreated {
		t.Fatalf("create provider status = %d: %s", created.Code, created.Body.String())
	}
	var response struct {
		Provider config.Upstream `json:"provider"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Get().Upstreams[0].AuthMode; got != "none" {
		t.Fatalf("created provider auth mode = %q, want none", got)
	}

	// A provider with a cached route keeps nothing dangling after the delete.
	if err := cfg.Update(func(c *config.Config) error {
		c.CachedRoutes = []config.CachedRoute{{Type: "chat", Model: "model-a", UpstreamID: response.Provider.ID, Identity: cfg.Get().Upstreams[0].RoutingIdentity(), CachedAt: time.Now()}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	deleted := keyManagementRequest(srv, http.MethodDelete, "/api/v1/providers/"+response.Provider.ID, "", testManagementToken)
	if deleted.Code != http.StatusOK {
		t.Fatalf("delete provider status = %d: %s", deleted.Code, deleted.Body.String())
	}
	if len(cfg.Get().Upstreams) != 0 {
		t.Fatalf("provider survived delete: %#v", cfg.Get().Upstreams)
	}
	if len(cfg.Get().CachedRoutes) != 0 {
		t.Fatalf("cached routes survived delete: %#v", cfg.Get().CachedRoutes)
	}

	missing := keyManagementRequest(srv, http.MethodDelete, "/api/v1/providers/"+response.Provider.ID, "", testManagementToken)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("second delete status = %d, want 404", missing.Code)
	}

	// Without the permission the route must not open.
	perms.DeleteAPIProviders = false
	if err := cfg.Update(func(c *config.Config) error {
		c.Server.Admin.KeyManagementPermissions = perms
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	denied := keyManagementRequest(srv, http.MethodDelete, "/api/v1/providers/anything", "", testManagementToken)
	if denied.Code != http.StatusForbidden {
		t.Fatalf("delete without permission status = %d, want 403", denied.Code)
	}
}

func TestKeyManagementAISenseKeyScopes(t *testing.T) {
	srv, cfg := testServer(t)
	perms := config.KeyManagementPermissions{CreateAISenseAPIKeys: true}
	setKeyManagementConfig(t, cfg, perms)

	created := keyManagementRequest(srv, http.MethodPost, "/api/v1/aisense-keys", `{"name":"automation","allowed_models":["model-a"],"rpm":5}`, testManagementToken)
	if created.Code != http.StatusCreated {
		t.Fatalf("create status = %d: %s", created.Code, created.Body.String())
	}
	var payload struct {
		Key config.APIKey `json:"key"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &payload); err != nil || payload.Key.Key == "" || payload.Key.Name != "automation" || !payload.Key.Enabled {
		t.Fatalf("created key = %#v, error=%v", payload.Key, err)
	}
	if got := keyManagementRequest(srv, http.MethodGet, "/api/v1/aisense-keys", "", testManagementToken).Code; got != http.StatusForbidden {
		t.Fatalf("view without permission status = %d, want 403", got)
	}
	if got := keyManagementRequest(srv, http.MethodDelete, "/api/v1/aisense-keys/"+payload.Key.ID, "", testManagementToken).Code; got != http.StatusForbidden {
		t.Fatalf("delete without permission status = %d, want 403", got)
	}

	perms.ViewAISenseAPIKeys = true
	perms.DeleteAISenseAPIKeys = true
	if err := cfg.Update(func(c *config.Config) error {
		c.Server.Admin.KeyManagementPermissions = perms
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	listed := keyManagementRequest(srv, http.MethodGet, "/api/v1/aisense-keys", "", testManagementToken)
	if listed.Code != http.StatusOK || !strings.Contains(listed.Body.String(), payload.Key.Key) {
		t.Fatalf("list response = %d %s", listed.Code, listed.Body.String())
	}
	deleted := keyManagementRequest(srv, http.MethodDelete, "/api/v1/aisense-keys/"+payload.Key.ID, "", testManagementToken)
	if deleted.Code != http.StatusOK || len(cfg.Get().APIKeys) != 0 {
		t.Fatalf("delete response = %d %s", deleted.Code, deleted.Body.String())
	}
}

func TestKeyManagementAISenseConfigPermissionExcludesAdminPortsAndCredentials(t *testing.T) {
	srv, cfg := testServer(t)
	perms := config.KeyManagementPermissions{ChangeAISenseConfig: true}
	up := &config.Upstream{
		ID: "provider-one", Name: "Provider One", BaseURL: "https://provider.example/v1",
		APIKeys: []string{"provider-secret"}, Models: []string{"model-a"}, Enabled: true,
	}
	setKeyManagementConfig(t, cfg, perms, up)

	updated := keyManagementRequest(srv, http.MethodPatch, "/api/v1/config", `{
		"routing":{"response_start_timeout_seconds":30},
		"auto_models_discovery":true,
		"usage":{"enabled":false},
		"model_discovery":{"enabled":false,"refresh_interval_minutes":30,"parallelism":2},
		"models":{"automatic_fallback":true,"automatic_variants":true,"text_match_percentage":90},
		"tier_pricing":{"enabled":false,"refresh_interval_minutes":30}
	}`, testManagementToken)
	if updated.Code != http.StatusOK {
		t.Fatalf("config patch status = %d: %s", updated.Code, updated.Body.String())
	}
	got := cfg.Get()
	if got.Routing.ResponseStartTimeoutSeconds != 30 || !got.AutoModelsDiscovery || got.Usage.Enabled ||
		got.ModelDiscovery.Enabled || got.ModelDiscovery.RefreshIntervalMinutes != 30 || got.ModelDiscovery.Parallelism != 2 ||
		!got.Models.AutomaticFallback || !got.Models.AutomaticVariants || got.Models.TextMatchPercentage != 90 ||
		got.TierPricing.Enabled || got.TierPricing.RefreshIntervalMinutes != 30 {
		t.Fatalf("supported settings were not updated: %#v", got)
	}

	for _, body := range []string{
		`{"server":{"admin":{"password":"attacker"}}}`,
		`{"server":{"openai":{"port":9000}}}`,
		`{"proxies":{"tor":{"socks_port":9150}}}`,
		`{"upstreams":[]}`,
		`{"api_keys":[]}`,
		`{"models":{"text_match_percentage":89}}`,
	} {
		res := keyManagementRequest(srv, http.MethodPatch, "/api/v1/config", body, testManagementToken)
		if res.Code != http.StatusBadRequest {
			t.Fatalf("unsupported config patch %s returned %d: %s", body, res.Code, res.Body.String())
		}
	}
	got = cfg.Get()
	if got.Server.Admin.Username != "admin" || got.Server.Admin.Password != "correct-horse" ||
		got.Server.Admin.Port != 8082 || got.Server.OpenAI.Port != 8080 ||
		len(got.Upstreams) != 1 || got.Upstreams[0].APIKeys[0] != "provider-secret" {
		t.Fatalf("config permission changed protected fields: %#v", got)
	}
	if res := keyManagementRequest(srv, http.MethodGet, "/api/v1/config", "", testManagementToken); res.Code != http.StatusMethodNotAllowed {
		t.Fatalf("config read status = %d, want 405", res.Code)
	}
}

func TestAdminKeyManagementTokenLifecycleAndRedaction(t *testing.T) {
	srv, cfg := testServer(t)
	adminRequest := func(method, path, body string) *httptest.ResponseRecorder {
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

	generated := adminRequest(http.MethodPost, "/admin/api/key-management/token", `{}`)
	if generated.Code != http.StatusOK {
		t.Fatalf("generate status = %d: %s", generated.Code, generated.Body.String())
	}
	var tokenResponse struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(generated.Body.Bytes(), &tokenResponse); err != nil || !strings.HasPrefix(tokenResponse.Token, "aisense_mgmt_") {
		t.Fatalf("generated token = %q, error=%v", tokenResponse.Token, err)
	}
	if cfg.Get().Server.Admin.KeyManagementToken != tokenResponse.Token {
		t.Fatal("generated token was not saved")
	}
	status := adminRequest(http.MethodGet, "/admin/api/key-management", "")
	if status.Code != http.StatusOK || strings.Contains(status.Body.String(), tokenResponse.Token) {
		t.Fatalf("status leaked token: %d %s", status.Code, status.Body.String())
	}

	state := adminRequest(http.MethodGet, "/admin/api/state", "")
	var stateConfig config.Config
	if err := json.Unmarshal(state.Body.Bytes(), &stateConfig); err != nil {
		t.Fatal(err)
	}
	if stateConfig.Server.Admin.KeyManagementToken != "" {
		t.Fatal("state endpoint exposed the management token")
	}

	saved := adminRequest(http.MethodPost, "/admin/api/key-management/permissions", `{"permissions":{"add_api_keys":true}}`)
	if saved.Code != http.StatusOK || !cfg.Get().Server.Admin.KeyManagementPermissions.AddAPIKeys {
		t.Fatalf("save permissions = %d %s", saved.Code, saved.Body.String())
	}
	revoked := adminRequest(http.MethodDelete, "/admin/api/key-management/token", "")
	if revoked.Code != http.StatusOK || cfg.Get().Server.Admin.KeyManagementToken != "" {
		t.Fatalf("revoke = %d %s", revoked.Code, revoked.Body.String())
	}
	if got := keyManagementRequest(srv, http.MethodGet, "/api/v1/providers", "", tokenResponse.Token).Code; got != http.StatusUnauthorized {
		t.Fatalf("revoked token status = %d, want 401", got)
	}
}

func TestAPIKeyUseVsManagementCreationScopesAndIsolation(t *testing.T) {
	srv, cfg := testServer(t)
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

	// Create a "use" key.
	useRes := adminReq(http.MethodPost, "/admin/api/key?mode=create", `{"name":"client-use","type":"use","enabled":true,"allowed_models":["gpt-5"]}`)
	if useRes.Code != http.StatusOK {
		t.Fatalf("create use key = %d: %s", useRes.Code, useRes.Body.String())
	}
	var useOut struct {
		Key config.APIKey `json:"key"`
	}
	if err := json.Unmarshal(useRes.Body.Bytes(), &useOut); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(useOut.Key.Key, "sk-") || useOut.Key.Type != config.APIKeyTypeUse {
		t.Fatalf("unexpected use key: %+v", useOut.Key)
	}

	// A "use" key cannot authenticate to the management API.
	if got := keyManagementRequest(srv, http.MethodGet, "/api/v1/providers", "", useOut.Key.Key).Code; got != http.StatusUnauthorized {
		t.Fatalf("use key on management API = %d, want 401", got)
	}

	// Create a "management" key with view_api_providers and view_aisense_api_keys.
	mgmtRes := adminReq(http.MethodPost, "/admin/api/key?mode=create", `{"name":"ops-mgmt","type":"management","enabled":true,"permissions":{"view_api_providers":true,"view_aisense_api_keys":true,"delete_aisense_api_keys":true}}`)
	if mgmtRes.Code != http.StatusOK {
		t.Fatalf("create management key = %d: %s", mgmtRes.Code, mgmtRes.Body.String())
	}
	var mgmtOut struct {
		Key config.APIKey `json:"key"`
	}
	if err := json.Unmarshal(mgmtRes.Body.Bytes(), &mgmtOut); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(mgmtOut.Key.Key, "aisense_mgmt_") || mgmtOut.Key.Type != config.APIKeyTypeManagement {
		t.Fatalf("unexpected management key: %+v", mgmtOut.Key)
	}

	// Allowed scope succeeds; disallowed scope returns 403.
	if got := keyManagementRequest(srv, http.MethodGet, "/api/v1/providers", "", mgmtOut.Key.Key).Code; got != http.StatusOK {
		t.Fatalf("management key GET /providers = %d, want 200", got)
	}
	if got := keyManagementRequest(srv, http.MethodPost, "/api/v1/providers", `{"base_url":"https://example.invalid/v1"}`, mgmtOut.Key.Key).Code; got != http.StatusForbidden {
		t.Fatalf("management key POST /providers without permission = %d, want 403", got)
	}

	// Management API /aisense-keys lists only proxy ("use") keys, never management keys, and cannot delete management keys.
	listed := keyManagementRequest(srv, http.MethodGet, "/api/v1/aisense-keys", "", mgmtOut.Key.Key)
	if listed.Code != http.StatusOK {
		t.Fatalf("GET /aisense-keys = %d: %s", listed.Code, listed.Body.String())
	}
	if !strings.Contains(listed.Body.String(), useOut.Key.ID) || strings.Contains(listed.Body.String(), mgmtOut.Key.ID) {
		t.Fatalf("GET /aisense-keys should expose only use keys, got: %s", listed.Body.String())
	}
	if del := keyManagementRequest(srv, http.MethodDelete, "/api/v1/aisense-keys/"+mgmtOut.Key.ID, "", mgmtOut.Key.Key); del.Code != http.StatusNotFound {
		t.Fatalf("DELETE management key via /aisense-keys = %d, want 404", del.Code)
	}

	// Editing cannot flip key type between use and management.
	flip := adminReq(http.MethodPost, "/admin/api/key?mode=edit", `{"id":"`+mgmtOut.Key.ID+`","name":"ops-mgmt","type":"use","enabled":true}`)
	if flip.Code != http.StatusBadRequest {
		t.Fatalf("flipping key type = %d, want 400: %s", flip.Code, flip.Body.String())
	}

	// Disabling the management key revokes its access immediately.
	disable := adminReq(http.MethodPost, "/admin/api/key?mode=edit", `{"id":"`+mgmtOut.Key.ID+`","name":"ops-mgmt","type":"management","enabled":false,"permissions":{"view_api_providers":true}}`)
	if disable.Code != http.StatusOK {
		t.Fatalf("disable management key = %d: %s", disable.Code, disable.Body.String())
	}
	if got := keyManagementRequest(srv, http.MethodGet, "/api/v1/providers", "", mgmtOut.Key.Key).Code; got != http.StatusUnauthorized {
		t.Fatalf("disabled management key = %d, want 401", got)
	}

	// Invalid type is rejected.
	if bad := adminReq(http.MethodPost, "/admin/api/key?mode=create", `{"name":"bad","type":"root","enabled":true}`); bad.Code != http.StatusBadRequest {
		t.Fatalf("invalid key type = %d, want 400", bad.Code)
	}
	_ = cfg
}
