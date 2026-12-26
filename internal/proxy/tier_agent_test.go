package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"aisense/internal/config"
	"aisense/internal/modelalias"
	"aisense/internal/pricing"
	"aisense/internal/routehealth"
)

func enableAgentTiers(t *testing.T, p *Proxy) {
	t.Helper()
	if err := p.Cfg.Update(func(c *config.Config) error {
		enabled := true
		c.Models.TierAgentFilter = &enabled
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAgentTiersFilterBeforePriceAndPreserveMiMoFallback(t *testing.T) {
	for _, online := range []bool{false, true} {
		for _, tier := range []string{"auto-best", "auto-cheap"} {
			t.Run(fmt.Sprintf("%s/online=%t", tier, online), func(t *testing.T) {
				var mu sync.Mutex
				var seen []string
				up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var body struct{ Model string }
					_ = json.NewDecoder(r.Body).Decode(&body)
					mu.Lock()
					seen = append(seen, body.Model)
					mu.Unlock()
					if body.Model != "mimo-v2.6-flash" {
						w.WriteHeader(404)
						_, _ = w.Write([]byte(`{"error":{"message":"model not found"}}`))
						return
					}
					_, _ = w.Write([]byte(okCompletion))
				}))
				defer up.Close()
				weak := []string{"mistral-nemo", "gpt-oss-120b", "gpt-3.5-turbo", "llama-3.1-8b", "mystery-ultra", "glm-4.5-distill"}
				good := []string{"mimo-v2-flash", "mimo-v2.5-pro", "mimo-v2.6-flash"}
				p := tierGateway(t, up.URL, append(weak, good...))
				enableAgentTiers(t, p)
				if online {
					prices := map[string]pricing.Entry{}
					for _, model := range weak {
						price := 1000.0
						if tier == "auto-cheap" {
							price = 0.0001
						}
						prices[modelalias.FamilyKey(model)] = pricing.Entry{Blended: price}
					}
					for i, model := range good {
						prices[modelalias.FamilyKey(model)] = pricing.Entry{Blended: float64(3 - i)}
					}
					cache := filepath.Join(t.TempDir(), "prices.json")
					body, _ := json.Marshal(map[string]any{"prices": prices})
					if err := os.WriteFile(cache, body, 0600); err != nil {
						t.Fatal(err)
					}
					p.Pricing = pricing.New(cache)
				}
				walk := p.tierWalk(tier, p.Cfg.Get().APIKeys[0])
				if len(walk) != 3 {
					t.Fatalf("filter lost agent models: %v", walk)
				}
				if tier == "auto-cheap" && online {
					wantCheap := []string{"mimo-v2.6-flash", "mimo-v2.5-pro", "mimo-v2-flash"}
					if !reflect.DeepEqual(walk, wantCheap) {
						t.Fatalf("auto-cheap online walk = %v, want %v", walk, wantCheap)
					}
				}
				if res := tierRequest(p, tier); res.Code != 200 {
					t.Fatalf("tier never reached the working agent: %d %s", res.Code, res.Body.String())
				}
				mu.Lock()
				defer mu.Unlock()
				for _, model := range seen {
					if ok, _ := modelalias.AgentEligibility(model); !ok {
						t.Fatalf("price admitted an excluded model: %v", seen)
					}
				}
				if tier == "auto-cheap" && online && !reflect.DeepEqual(seen, []string{"mimo-v2.6-flash"}) {
					t.Fatalf("auto-cheap should hit most cost-effective model first: %v", seen)
				}
			})
		}
	}
}

func TestAgentTierUnknownManualAdmissionAndDirectAccess(t *testing.T) {
	up, received := tierUpstream(t)
	defer up.Close()
	p := tierGateway(t, up.URL, []string{"my-verified-coder"})
	enableAgentTiers(t, p)
	r := httptest.NewRequest("GET", "/v1/models", nil)
	r.Header.Set("Authorization", "Bearer gateway")
	listed := httptest.NewRecorder()
	p.ServeOpenAI(listed, r)
	if listed.Code != 200 || strings.Contains(listed.Body.String(), `"id":"auto-best"`) || strings.Contains(listed.Body.String(), `"id":"auto-cheap"`) {
		t.Fatalf("an empty eligible tier should not be advertised: %d %s", listed.Code, listed.Body.String())
	}
	if res := tierRequest(p, "auto-cheap"); res.Code != 503 || len(received()) != 0 {
		t.Fatal("an unknown family must not be automatically trusted")
	}
	if res := tierRequest(p, "my-verified-coder"); res.Code != 200 {
		t.Fatal("strict filtering must not disable direct requests")
	}
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Models.TierAgentAllowModels = []string{"my-verified-coder*"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if res := tierRequest(p, "auto-best"); res.Code != 200 || len(received()) != 2 {
		t.Fatal("manual admission did not restore an operator-verified agent")
	}
}

func TestAgentTierRechecksUnderlyingRawModel(t *testing.T) {
	up, received := tierUpstream(t)
	defer up.Close()
	p := tierGateway(t, up.URL, []string{"gpt-5.6-sol", "mimo-v2-flash"})
	enableAgentTiers(t, p)
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Upstreams[0].ModelAliases = map[string][]string{"gpt-5.6-sol": {"mistralai/mistral-nemo"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if res := tierRequest(p, "auto-best"); res.Code != 200 {
		t.Fatalf("valid fallback failed: %d %s", res.Code, res.Body.String())
	}
	if got := received(); !reflect.DeepEqual(got, []string{"mimo-v2-flash"}) {
		t.Fatalf("a premium alias concealed a weak backend: %v", got)
	}
}

func TestAgentTierLearnsToolsRejectionOnlyForExactEndpoint(t *testing.T) {
	var rejectedCalls atomic.Int32
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rejectedCalls.Add(1)
		w.WriteHeader(400)
		_, _ = w.Write([]byte(`{"error":{"message":"Tool use is not supported by this model"}}`))
	}))
	defer bad.Close()
	var goodCalls atomic.Int32
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		goodCalls.Add(1)
		var body map[string]json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&body)
		if len(body["tools"]) == 0 {
			t.Error("agent tools were removed during fallback")
		}
		_, _ = w.Write([]byte(okCompletion))
	}))
	defer good.Close()
	p := tierGateway(t, bad.URL, []string{"glm-5.3"})
	enableAgentTiers(t, p)
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Upstreams[0].ID = "bad"
		c.Upstreams = append(c.Upstreams, &config.Upstream{ID: "good", Enabled: true, Priority: 1, Type: "openai", BaseURL: good.URL, AuthMode: "none", Models: []string{"glm-5.3"}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	request := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"auto-cheap","messages":[],"tools":[{"type":"function","function":{"name":"read","parameters":{"type":"object"}}}]}`))
		r.Header.Set("Authorization", "Bearer gateway")
		w := httptest.NewRecorder()
		p.ServeOpenAI(w, r)
		return w
	}
	if res := request(); res.Code != 200 || rejectedCalls.Load() != 1 || goodCalls.Load() != 1 {
		t.Fatalf("initial fallback failed: %d bad=%d good=%d", res.Code, rejectedCalls.Load(), goodCalls.Load())
	}
	if !p.tierToolRouteRejected(p.Cfg.Get().Upstreams[0], "glm-5.3") || p.tierToolRouteRejected(p.Cfg.Get().Upstreams[1], "glm-5.3") {
		t.Fatal("tool incompatibility was not scoped to the exact endpoint")
	}
	// Remove ordinary health penalties and the working provider: the learned
	// incompatibility alone must stop another request to the bad route.
	p.Health = routehealth.New()
	if err := p.Cfg.Update(func(c *config.Config) error { c.Upstreams[1].Enabled = false; return nil }); err != nil {
		t.Fatal(err)
	}
	if res := request(); res.Code != 503 || rejectedCalls.Load() != 1 {
		t.Fatal("tier reprobed a route already known not to support tools")
	}
	if err := p.Cfg.Update(func(c *config.Config) error { c.Upstreams[0].BaseURL = good.URL; return nil }); err != nil {
		t.Fatal(err)
	}
	if res := request(); res.Code != 200 || goodCalls.Load() != 2 {
		t.Fatal("changing the endpoint did not invalidate stale incompatibility evidence")
	}
}

func TestAgentTierRejectionEvidenceDoesNotPunishValidToolModes(t *testing.T) {
	for _, step := range []struct {
		status int
		msg    string
		tools  string
		want   bool
	}{
		{400, "Tool use is not supported by this model", `[{}]`, true},
		{422, "unsupported parameter: tools", `[{}]`, true},
		{400, "tool_choice required is not supported", `[{}]`, false},
		{400, "parallel_tool_calls is unsupported", `[{}]`, false},
		{400, "unsupported tool type: custom", `[{}]`, false},
		{400, "tools contain unsupported JSON schema", `[{}]`, false},
		{429, "Tool use is not supported", `[{}]`, false},
		{401, "Tool use is not supported", `[{}]`, false},
		{400, "Invalid arguments: field path is required", `[{}]`, false},
		{400, "Tool use is not supported", `[]`, false},
		{200, "Completed the task", `[{}]`, false},
	} {
		p := &Proxy{}
		up := &config.Upstream{ID: "up", BaseURL: "https://example.invalid", Type: "openai"}
		errBody, _ := json.Marshal(map[string]any{"error": map[string]string{"message": step.msg}})
		fr := &forwardResult{status: step.status, body: errBody}
		if got := p.rememberTierToolRejection(up, "glm-5.3", []byte(`{"tools":`+step.tools+`}`), fr, nil); got != step.want {
			t.Errorf("%d %s: learned=%t want=%t", step.status, step.msg, got, step.want)
		}
	}
}
