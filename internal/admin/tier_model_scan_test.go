package admin

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"aisense/internal/config"
	"aisense/internal/protocol"
)

func TestDashboardScanTestsOnlyTierModelsAndPermittedKeys(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]int{}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if key == "" {
			key = r.Header.Get("X-Api-Key")
		}
		if key != "key-a" && key != "key-b" {
			t.Errorf("tested an upstream outside the tier lists: %q", key)
		}
		if strings.HasSuffix(r.URL.Path, "/models") {
			// Includes eligible remote-only names and excluded models, while
			// omitting a working configured deployment.
			io.WriteString(w, `{"data":[{"id":"gpt-5.1"},{"id":"gpt-5.4"},{"id":"gemma-4-12b-it"},{"id":"custom-coder"}]}`)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if batchProbe(w, r, body) {
			return
		}
		model, _ := body["model"].(string)
		mu.Lock()
		seen[key+":"+model]++
		mu.Unlock()
		batchModelReply(w, body, protocol.Chat)
	}))
	defer api.Close()
	s, cfg := testServer(t)
	if err := cfg.Update(func(c *config.Config) error {
		filter := true
		c.Models.TierAgentFilter = &filter
		c.Models.TierAgentAllowModels = []string{"custom-coder"}
		c.Models.TierIgnoredModels = []string{"gpt-5.4", "gpt-oss-*"}
		c.Upstreams = []*config.Upstream{
			{ID: "up", Enabled: true, AuthMode: "swap", BaseURL: api.URL + "/enabled", APIKeys: []string{"key-a", "key-b"},
				Models:           []string{"gpt-5.5", "gpt-5.4", "gpt-5.3", "gpt-5.2", "gpt-5.6-sol", "gemma-4-12b-it", "custom-coder", "*"},
				ModelAliases:     map[string][]string{"gpt-5.5": {"vendor/gpt-5.5"}, "gpt-5.6-sol": {"openai/gpt-oss-120b"}},
				AllowedModels:    []string{"gpt-5.5", "gpt-5.4", "gpt-5.3", "gpt-5.6-sol", "gemma-4-12b-it", "custom-coder"},
				BlockedModels:    []string{"gpt-5.3"},
				KeyBlockedModels: map[string][]string{config.KeyFingerprint("key-b"): {"vendor/gpt-5.5"}}},
			{ID: "disabled", Enabled: false, AuthMode: "swap", BaseURL: api.URL + "/disabled", APIKeys: []string{"disabled-key"}, Models: []string{"gpt-5.5"}},
			{ID: "hidden", Enabled: true, HiddenInvalid: true, AuthMode: "swap", BaseURL: api.URL + "/hidden", APIKeys: []string{"hidden-key"}, Models: []string{"gpt-5.5"}},
			{ID: "excluded-only", Enabled: true, AuthMode: "swap", BaseURL: api.URL + "/excluded", APIKeys: []string{"excluded-key"}, Models: []string{"gemma-4-12b-it"}},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := runBatch(t, s, `{"read_only":true,"cache_responses":true,"include_disabled":true,"checks":{"responses":true,"mode":"only_response","tier_models_only":true},"confirm":true}`)
	if w.Code != 200 {
		t.Fatalf("scan failed: %d %s", w.Code, w.Body.String())
	}
	want := map[string]int{"key-a:vendor/gpt-5.5": 1, "key-a:custom-coder": 1, "key-b:custom-coder": 1}
	if !reflect.DeepEqual(seen, want) {
		t.Fatalf("tier scan sent the wrong model/key combinations: got=%v want=%v", seen, want)
	}
	if len(cfg.Get().CachedRoutes) != 3 {
		t.Fatal("verified tier combinations were not cached")
	}
	var result struct {
		Total int `json:"total"`
	}
	json.Unmarshal(w.Body.Bytes(), &result)
	if result.Total != 1 {
		t.Fatalf("upstreams with no tier routes were included: %d", result.Total)
	}
}

func TestTierScanUsesFullPoolAndHonorsFilterToggle(t *testing.T) {
	policy := config.ModelsCfg{TierAgentAllowModels: []string{"custom-coder-*"}}
	up := &config.Upstream{Enabled: true, AuthMode: "none"}
	for i := 0; i < 12; i++ {
		up.Models = append(up.Models, fmt.Sprintf("custom-coder-%d", i))
	}
	if got := tierTestModelRoutes(policy, up); len(got) != 12 {
		t.Fatalf("tier scan was truncated to a sample: %d", len(got))
	}
	up.Models = append(up.Models, "gemma-4-12b-it", "gpt-5.4")
	policy.TierIgnoredModels = []string{"gpt-5.4"}
	if tierTestModelRoutes(policy, up)["gemma-4-12b-it"] {
		t.Fatal("unapproved model bypassed the agent filter")
	}
	filter := false
	policy.TierAgentFilter = &filter
	got := tierTestModelRoutes(policy, up)
	if !got["gemma-4-12b-it"] || got["gpt-5.4"] {
		t.Fatal("scan did not use the tier filter toggle/exclusions")
	}
}

func TestTierScanRequiresReadOnlyResponseChecks(t *testing.T) {
	s, _ := testServer(t)
	for _, body := range []string{
		`{"checks":{"responses":true,"mode":"only_response","tier_models_only":true},"confirm":true}`,
		`{"read_only":true,"checks":{"models":true,"mode":"list_models","tier_models_only":true}}`,
	} {
		if w := runBatch(t, s, body); w.Code != 400 {
			t.Fatal("tier scope accepted incompatible test mode")
		}
	}
}
