package admin

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"aisense/internal/config"
	"aisense/internal/protocol"
)

func TestModelAvailabilityScanCachesEveryVerifiedCredentialAndRetainsConfiguration(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			// The working configured deployment is absent from this catalog.
			io.WriteString(w, `{"data":[{"id":"gpt-error"}]}`)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if batchProbe(w, r, body) {
			return
		}
		if body["model"] == "gpt-error" {
			// A 200 containing an error is not a model response.
			io.WriteString(w, `{"error":{"message":"model unavailable"}}`)
			return
		}
		if _, legacy := body["max_tokens"]; legacy {
			w.WriteHeader(400)
			io.WriteString(w, `{"error":{"message":"Unsupported parameter: 'max_tokens'. Use 'max_completion_tokens' instead."}}`)
			return
		}
		if body["max_completion_tokens"] != float64(2048) {
			t.Error("scan compatibility retry changed the explicit output allowance")
		}
		batchModelReply(w, body, protocol.Chat)
	}))
	defer api.Close()
	s, cfg := testServer(t)
	if err := cfg.Update(func(c *config.Config) error {
		c.Upstreams = []*config.Upstream{{ID: "up", Enabled: true, AuthMode: "swap", BaseURL: api.URL, APIKeys: []string{"first-key", "second-key"}, Models: []string{"gpt-good", "gpt-error"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := runBatch(t, s, `{"read_only":true,"cache_responses":true,"checks":{"responses":true,"mode":"only_response","max_models":0},"confirm":true}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"changed":0`) {
		t.Fatalf("scan failed: %d %s", w.Code, w.Body.String())
	}
	loaded, err := config.Load(cfg.Path())
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Get().CachedRoutes) != 2 {
		t.Fatalf("wanted two distinct successful credentials, got %d", len(loaded.Get().CachedRoutes))
	}
	for _, r := range loaded.Get().CachedRoutes {
		if r.Model != "gpt-good" || r.UpstreamModel != "gpt-good" || r.Type != "openai" || r.KeyFingerprint == "" {
			t.Fatal("cached a failed or unidentified response")
		}
	}
	up := loaded.Get().Upstreams[0]
	if len(up.APIKeys) != 2 || len(up.KeyBlockedModels) != 0 || len(up.BlockedModels) != 0 || !up.Enabled {
		t.Fatal("availability scan changed keys/models/upstream settings")
	}
	for _, bad := range []string{
		`{"cache_responses":true,"checks":{"responses":true,"mode":"only_response"},"confirm":true}`,
		`{"cache_responses":true,"read_only":true,"checks":{"models":true,"mode":"list_models"}}`,
	} {
		if w := runBatch(t, s, bad); w.Code != 400 {
			t.Fatal("accepted cache warming outside safe response mode")
		}
	}
}
