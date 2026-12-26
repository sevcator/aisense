package admin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"aisense/internal/config"
	"aisense/internal/modelalias"
	"aisense/internal/pricing"
	"aisense/internal/protocol"
)

func TestLimitedModelSelectionRankingAndAdvertisedRoutes(t *testing.T) {
	s := &Server{}
	raw := []string{"gemini-2.5-flash-lite", "gpt-5", "provider/claude-opus-4.6", "provider/gpt-5", "text-embedding-3", "sora", "auto-best", "*"}
	selected, families := s.selectTestModels(raw, &config.Upstream{}, 5, nil)
	if len(selected) != 3 || families[0] != "claude-opus-4.6" || selected[0] != "provider/claude-opus-4.6" || selected[1] != "gpt-5" {
		t.Fatalf("not the best unique advertised chat models: raw=%v families=%v", selected, families)
	}
	up := &config.Upstream{ModelAliases: map[string][]string{"claude-opus-4.6": {"opaque-route", "stale-route"}}}
	selected, families = s.selectTestModels([]string{"opaque-route", "gpt-5"}, up, 1, nil)
	if !reflect.DeepEqual(selected, []string{"opaque-route"}) || !reflect.DeepEqual(families, []string{"claude-opus-4.6"}) {
		t.Fatalf("explicit alias ownership not preserved: %v %v", selected, families)
	}
	selected, frozen := s.selectTestModels([]string{"gpt-5", "stale-route"}, up, 1, families)
	if !reflect.DeepEqual(selected, []string{"stale-route"}) || !reflect.DeepEqual(frozen, families) {
		t.Fatal("credential-specific advertised alias did not use frozen family")
	}
	selected, _ = s.selectTestModels([]string{"gpt-5", "unrelated-route"}, up, 1, families)
	if len(selected) != 0 {
		t.Fatalf("selected an unadvertised family or synthesized route: %v", selected)
	}
}

func TestLimitedModelSelectionUsesCachedPrices(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "prices.json")
	body, _ := json.Marshal(map[string]any{"prices": map[string]pricing.Entry{
		modelalias.FamilyKey("gpt-5-mini"):      {Blended: 20},
		modelalias.FamilyKey("claude-opus-4.6"): {Blended: 1},
	}})
	if err := os.WriteFile(cache, body, 0600); err != nil {
		t.Fatal(err)
	}
	s := &Server{Pricing: pricing.New(cache)}
	selected, _ := s.selectTestModels([]string{"claude-opus-4.6", "gpt-5-mini"}, &config.Upstream{}, 1, nil)
	if !reflect.DeepEqual(selected, []string{"gpt-5-mini"}) {
		t.Fatalf("cached best-tier price ranking not used: %v", selected)
	}
}

func TestLimitedModelRequestValidation(t *testing.T) {
	s, _ := testServer(t)
	for _, body := range []string{
		`{"checks":{"responses":true,"max_models":-1},"confirm":true}`,
		`{"checks":{"responses":true,"max_models":9},"confirm":true}`,
		`{"checks":{"max_models":5},"confirm":true}`,
	} {
		if w := runBatch(t, s, body); w.Code != 400 {
			t.Fatalf("invalid model limit accepted: %s", body)
		}
	}
}

func TestBatchDiscoveryWaitIsCancellable(t *testing.T) {
	s, cfg := testServer(t)
	s.discoveryRun.Lock()
	defer s.discoveryRun.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/", strings.NewReader(`{"checks":{"responses":true,"max_models":5},"confirm":true}`)).WithContext(ctx)
	before := cfg.Get()
	s.streamTestAllUpstreams(w, r)
	if cfg.Get() != before || !strings.Contains(w.Body.String(), `"type":"heartbeat"`) || strings.Contains(w.Body.String(), `"type":"start"`) {
		t.Fatal("discovery wait mutated config or failed to retain cancellation")
	}
	if !s.testMu.TryLock() {
		t.Fatal("batch lock was not released after cancellation")
	}
	s.testMu.Unlock()
}

func TestLimitedBatchProtectsUnselectedModelsAndAliases(t *testing.T) {
	for _, scenario := range []string{"six-models", "three-models", "two-aliases", "all-default"} {
		t.Run(scenario, func(t *testing.T) {
			models := []string{"claude-opus-4.6", "gpt-5", "gemini-2.5-pro", "grok-4", "kimi-k2", "gemini-2.5-flash-lite"}
			if scenario == "three-models" {
				models = models[:3]
			} else if scenario == "two-aliases" {
				models = []string{"gpt-5", "provider/gpt-5"}
			}
			var mu sync.Mutex
			seen := map[string]int{}
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/models") {
					data := []map[string]string{}
					for _, raw := range models {
						data = append(data, map[string]string{"id": raw})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
					return
				}
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if batchProbe(w, r, body) {
					return
				}
				mu.Lock()
				seen[body["model"].(string)]++
				mu.Unlock()
				w.WriteHeader(400)
				_, _ = io.WriteString(w, `{"error":{"code":"model_not_found"}}`)
			}))
			defer api.Close()
			s, cfg := testServer(t)
			if err := cfg.Update(func(c *config.Config) error {
				c.Upstreams = []*config.Upstream{{ID: "sample", Enabled: true, BaseURL: api.URL, APIKeys: []string{"fixture-key"}, Models: models}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			limit := `,"max_models":5`
			if scenario == "all-default" {
				limit = ""
			}
			w := runBatch(t, s, `{"checks":{"responses":true,"mode":"create_file"`+limit+`},"tasks":{"delete_invalid":true},"confirm":true}`)
			retain := scenario == "six-models" || scenario == "two-aliases"
			if w.Code != 200 || (len(cfg.Get().Upstreams) == 1) != retain {
				t.Fatalf("incorrect sampled deletion: %d %s", w.Code, w.Body.String())
			}
			want := len(models)
			if scenario == "six-models" {
				want = 5
			} else if scenario == "two-aliases" {
				want = 1
			}
			mu.Lock()
			defer mu.Unlock()
			if len(seen) != want {
				t.Fatalf("wrong sample size: %v", seen)
			}
			for _, calls := range seen {
				if calls != 2 {
					t.Fatal("sampled failure not confirmed twice")
				}
			}
			if retain {
				up := cfg.Get().Upstreams[0]
				if len(up.APIKeys) != 1 || len(up.KeyBlockedModels[config.KeyFingerprint("fixture-key")]) != want {
					t.Fatal("credential removed or blocks escaped exact tested routes")
				}
				if scenario == "six-models" && (seen["gemini-2.5-flash-lite"] != 0 || up.KeyModelBlocked("fixture-key", "gemini-2.5-flash-lite")) {
					t.Fatal("untested budget model was probed or blocked")
				}
			}
		})
	}
}

func TestLimitedBatchFreezesFamiliesAcrossCredentials(t *testing.T) {
	models := []string{"claude-opus-4.6", "gpt-5", "gemini-2.5-pro", "grok-4", "kimi-k2", "gemini-2.5-flash-lite"}
	var mu sync.Mutex
	seen := map[string]bool{}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if strings.HasSuffix(r.URL.Path, "/models") {
			data := []map[string]string{}
			for _, raw := range models {
				if key == "second" && raw == "claude-opus-4.6" {
					continue
				}
				data = append(data, map[string]string{"id": raw})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if batchProbe(w, r, body) {
			return
		}
		mu.Lock()
		seen[body["model"].(string)] = true
		mu.Unlock()
		batchModelReply(w, body, protocol.Chat)
	}))
	defer api.Close()
	s, cfg := testServer(t)
	if err := cfg.Update(func(c *config.Config) error {
		c.Upstreams = []*config.Upstream{{ID: "sample", Enabled: true, BaseURL: api.URL, APIKeys: []string{"first", "second"}, Models: models}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := cfg.Get()
	w := runBatch(t, s, `{"checks":{"responses":true,"mode":"create_file","max_models":5},"confirm":true}`)
	mu.Lock()
	defer mu.Unlock()
	if w.Code != 200 || cfg.Get() != before || len(seen) != 5 || seen["gemini-2.5-flash-lite"] {
		t.Fatalf("selected more than five families across credentials: %v %s", seen, w.Body.String())
	}
}
