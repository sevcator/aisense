package admin

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"aisense/internal/config"
	"aisense/internal/protocol"
)

// limitAPI serves catalog and probes; limit picks an error reply for an
// inference request (status 0 answers the probe correctly).
func limitAPI(t *testing.T, catalog string, limit func(model string) (int, string)) (*httptest.Server, func(string) int) {
	t.Helper()
	var mu sync.Mutex
	calls := map[string]int{}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			_, _ = io.WriteString(w, catalog)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if batchProbe(w, r, body) {
			return
		}
		model, _ := body["model"].(string)
		mu.Lock()
		calls[model]++
		mu.Unlock()
		if status, reply := limit(model); status != 0 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, reply)
			return
		}
		batchModelReply(w, body, protocol.Chat)
	}))
	t.Cleanup(api.Close)
	return api, func(model string) int { mu.Lock(); defer mu.Unlock(); return calls[model] }
}

type batchSummary struct {
	Ignored int              `json:"ignored_count"`
	OK      int              `json:"ok_count"`
	Changed int              `json:"changed"`
	Results []map[string]any `json:"results"`
}

func runLimitBatch(t *testing.T, apiURL string, keys []string) (batchSummary, *config.Manager) {
	t.Helper()
	s, cfg := testServer(t)
	if err := cfg.Update(func(c *config.Config) error {
		c.Upstreams = []*config.Upstream{{ID: "up", Enabled: true, BaseURL: apiURL, APIKeys: keys, Models: []string{"*"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := runBatch(t, s, `{"ignore_limited":true,"checks":{"responses":true,"mode":"tool_call"},"tasks":{"delete_invalid":true},"confirm":true}`)
	var summary batchSummary
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &summary) != nil || len(summary.Results) != 1 {
		t.Fatalf("batch failed: %d %s", w.Code, w.Body.String())
	}
	return summary, cfg
}

func TestCreditLimitStillTestsFreeModels(t *testing.T) {
	catalog := `{"data":[
		{"id":"a-paid","pricing":{"prompt":"0.000001","completion":"0.000002"}},
		{"id":"b-paid"},
		{"id":"c-model:free"},
		{"id":"d-zero","pricing":{"prompt":"0","completion":0}}
	]}`
	noCredits := `{"error":{"code":402,"message":"Insufficient credits. This account never purchased credits.","metadata":{"limit_source":"openrouter_credits"}}}`
	api, calls := limitAPI(t, catalog, func(model string) (int, string) {
		if strings.HasSuffix(model, "-paid") {
			return 402, noCredits
		}
		return 0, ""
	})
	summary, cfg := runLimitBatch(t, api.URL, []string{"no-credits"})
	result := summary.Results[0]
	if summary.Ignored != 0 || summary.OK != 1 || result["succeeded"] != float64(2) || result["paid_untested"] != float64(1) || result["blocked"] != float64(0) {
		t.Fatalf("free models were not tested after a credit limit: %+v", summary)
	}
	if calls("a-paid") != 1 || calls("b-paid") != 0 || calls("c-model:free") == 0 || calls("d-zero") == 0 {
		t.Fatalf("calls a=%d b=%d c=%d d=%d", calls("a-paid"), calls("b-paid"), calls("c-model:free"), calls("d-zero"))
	}
	if up := cfg.Get().Upstreams[0]; len(up.APIKeys) != 1 || len(up.KeyBlockedModels) != 0 {
		t.Fatalf("credit limit changed the credential: keys=%d blocks=%v", len(up.APIKeys), up.KeyBlockedModels)
	}
}

func TestCreditLimitWithoutFreeModelsStopsCredential(t *testing.T) {
	api, calls := limitAPI(t, `{"data":[{"id":"a-paid"},{"id":"b-paid"}]}`, func(string) (int, string) {
		return 402, `{"error":{"message":"Insufficient balance"}}`
	})
	summary, _ := runLimitBatch(t, api.URL, []string{"no-credits"})
	if summary.Ignored != 1 || calls("b-paid") != 0 {
		t.Fatalf("credit limit without free models must stay credential-wide: b=%d %+v", calls("b-paid"), summary)
	}
}

func TestFreeModelCreditLimitStopsCredential(t *testing.T) {
	api, calls := limitAPI(t, `{"data":[{"id":"a:free"},{"id":"b:free"},{"id":"c-paid"}]}`, func(string) (int, string) {
		return 402, `{"error":{"message":"Insufficient credits"}}`
	})
	summary, _ := runLimitBatch(t, api.URL, []string{"no-credits"})
	if summary.Ignored != 1 || calls("b:free")+calls("c-paid") != 0 {
		t.Fatalf("a credit limit on a free model is the credential's: %+v", summary)
	}
}

func TestSharedPoolLimitOnlySkipsThatModel(t *testing.T) {
	pool := `{"error":{"message":"Provider returned error","code":429,"metadata":{"raw":"a-model:free is temporarily rate-limited upstream. Please retry shortly.","limit_source":"upstream_provider_shared_pool"}}}`
	api, calls := limitAPI(t, `{"data":[{"id":"a-model:free"},{"id":"b-model"},{"id":"c-model"}]}`, func(model string) (int, string) {
		if model == "a-model:free" {
			return 429, pool
		}
		return 0, ""
	})
	summary, _ := runLimitBatch(t, api.URL, []string{"key"})
	result := summary.Results[0]
	if summary.Ignored != 0 || result["succeeded"] != float64(2) || result["limited_routes"] != float64(1) || calls("c-model") == 0 {
		t.Fatalf("a shared-pool limit stopped the credential: %+v", summary)
	}
}

func TestRepeatedModelNamedRateLimitsBecomeCredentialLimit(t *testing.T) {
	models := []string{"m1", "m2", "m3", "m4", "m5"}
	var catalog []string
	for _, m := range models {
		catalog = append(catalog, fmt.Sprintf(`{"id":%q}`, m))
	}
	api, calls := limitAPI(t, `{"data":[`+strings.Join(catalog, ",")+`]}`, func(model string) (int, string) {
		return 429, fmt.Sprintf(`{"error":{"message":"Rate limit reached for %s in organization org-1 on requests per min"}}`, model)
	})
	summary, _ := runLimitBatch(t, api.URL, []string{"key"})
	if summary.Ignored != 1 || calls("m4") != 0 || calls("m5") != 0 {
		t.Fatalf("model-named limits never escalated: m4=%d m5=%d %+v", calls("m4"), calls("m5"), summary)
	}
}

func TestBatchDoesNotRetryMinuteWindowBeforeSharedReset(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			io.WriteString(w, `{"data":[{"id":"glm-5.3"}]}`)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if batchProbe(w, r, body) {
			return
		}
		mu.Lock()
		calls++
		mu.Unlock()
		w.WriteHeader(429)
		io.WriteString(w, `{"error":{"message":"Model TPM/RPM limit exceeded"}}`)
	}))
	defer api.Close()
	summary, cfg := runLimitBatch(t, api.URL, []string{"key"})
	mu.Lock()
	sent := calls
	mu.Unlock()
	if summary.Ignored != 1 || sent != 1 || summary.Results[0]["limited_keys"] != float64(1) {
		t.Fatalf("scan retried before reset or lost the original limit: calls=%d ignored=%d", sent, summary.Ignored)
	}
	if up := cfg.Get().Upstreams[0]; len(up.APIKeys) != 1 || len(up.KeyBlockedModels) != 0 {
		t.Fatal("a temporary rate limit removed or blocked the credential")
	}
}

func TestBatchMarksVerifiedUpstreamAvailableAndRequeuesDiscovery(t *testing.T) {
	api, _ := limitAPI(t, `{"data":[{"id":"model"}]}`, func(string) (int, string) { return 0, "" })
	s, cfg := testServer(t)
	if err := cfg.Update(func(c *config.Config) error {
		c.ModelDiscovery.Enabled = true
		c.Upstreams = []*config.Upstream{
			{ID: "up", Enabled: true, BaseURL: api.URL, APIKeys: []string{"key"}, Models: []string{"*"}, ModelsRefreshError: "no key returned a valid model list: HTTP 429", ModelsRefreshedAt: time.Now()},
			{ID: "untested", Enabled: true, BaseURL: api.URL + "/other", APIKeys: []string{"key"}, Models: []string{"*"}, ModelsRefreshError: "no key returned a valid model list: HTTP 404", ModelsRefreshedAt: time.Now()},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if rec := s.healthManager().Snapshot(cfg.Get().Upstreams)[0]; rec.Status != "ready" {
		t.Fatalf("fixture status = %s", rec.Status)
	}
	before := cfg.Get()
	w := runBatch(t, s, `{"ids":["up"],"checks":{"responses":true,"mode":"only_response"},"confirm":true}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"ok_count":1`) {
		t.Fatalf("batch: %d %s", w.Code, w.Body.String())
	}
	if cfg.Get() != before {
		t.Fatal("recording verified upstreams rewrote the configuration")
	}
	if rec := s.healthManager().Snapshot(cfg.Get().Upstreams)[0]; rec.Status != "available" {
		t.Fatalf("verified upstream status = %s", rec.Status)
	}
	s.discoveryMu.Lock()
	queued, other := s.discoveryPending["up"], s.discoveryPending["untested"]
	s.discoveryMu.Unlock()
	if !queued || other {
		t.Fatalf("discovery requeue: tested=%v untested=%v", queued, other)
	}
}

func TestLimitScopeClassification(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   string
	}{
		{402, `{"error":{"message":"Insufficient credits. This account never purchased credits."}}`, limitPaid},
		{403, `{"code":"INSUFFICIENT_BALANCE","message":"Insufficient account balance"}`, limitPaid},
		{429, `{"error":{"message":"Provider returned error","metadata":{"raw":"x is temporarily rate-limited upstream","limit_source":"upstream_provider_shared_pool"}}}`, limitPool},
		{429, `{"error":{"message":"Rate limit reached for gpt-4o-mini in organization org-1"}}`, limitRoute},
		{429, `{"error":{"code":"quota_exceeded","message":"Daily quota exceeded (100/100 requests today)"}}`, limitAccount},
		{429, `{"error":{"message":"Too many requests"}}`, limitAccount},
	} {
		if got := limitScope(tc.status, []byte(tc.body), "gpt-4o-mini"); got != tc.want {
			t.Errorf("%d %s: got %q, want %q", tc.status, tc.body, got, tc.want)
		}
	}
	if limitScope(402, []byte(`{"error":{"message":"Insufficient credits"}}`), "") != limitAccount {
		t.Fatal("a catalog or probe limit must stay credential-wide")
	}
	var items []map[string]any
	_ = json.Unmarshal([]byte(`[{"id":"paid","pricing":{"prompt":"0.1","completion":"0"}},{"id":"zero","pricing":{"prompt":"0","completion":"0"}},{"id":"plain"}]`), &items)
	hints := catalogHints(items)
	if hints["paid"].free || !hints["zero"].free || hints["plain"].free || !freeRouteName("vendor/model:free") || !freeRouteName("laguna-s-2.1-free") || freeRouteName("freedom-7b") {
		t.Fatalf("free route detection: %+v", hints)
	}
}
