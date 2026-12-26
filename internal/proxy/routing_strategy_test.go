package proxy

import (
	"aisense/internal/routehealth"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"aisense/internal/config"
)

type routingCalls struct {
	mu    sync.Mutex
	items []string
}

func useMeasuredRouting(t *testing.T, p *Proxy) {
	t.Helper()
	if err := p.Cfg.Update(func(c *config.Config) error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func (calls *routingCalls) upstream(t *testing.T, id string, models []string, status int) *config.Upstream {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Model string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		calls.mu.Lock()
		calls.items = append(calls.items, id+"/"+body.Model)
		calls.mu.Unlock()
		w.WriteHeader(status)
		if status == http.StatusOK {
			_, _ = w.Write([]byte(okCompletion))
		} else {
			_, _ = w.Write([]byte(`{"error":{"message":"model not found"}}`))
		}
	}))
	t.Cleanup(server.Close)
	return &config.Upstream{ID: id, Enabled: true, Type: "openai", AuthMode: "none", BaseURL: server.URL, Models: models}
}

func (calls *routingCalls) snapshot() []string {
	calls.mu.Lock()
	defer calls.mu.Unlock()
	return append([]string(nil), calls.items...)
}

func TestTierSearchExhaustsCachedPairsBeforeCatalog(t *testing.T) {
	for _, tier := range []string{"auto-best", "auto-cheap"} {
		t.Run(tier, func(t *testing.T) {
			calls := &routingCalls{}
			models := []string{"mimo-v2-flash", "claude-sonnet-4.6"}
			a := calls.upstream(t, "cached-a", models, http.StatusNotFound)
			b := calls.upstream(t, "cached-b", models, http.StatusNotFound)
			search := calls.upstream(t, "search", models, http.StatusOK)
			p := tierGateway(t, a.BaseURL, models)
			order := p.tierWalk(tier, p.Cfg.Get().APIKeys[0])
			if len(order) != 2 {
				t.Fatalf("unexpected model ranking: %v", order)
			}
			a.Models, b.Models, search.Models = []string{order[0]}, []string{order[1]}, []string{order[0]}
			search.Priority = -100
			if err := p.Cfg.Update(func(c *config.Config) error {
				c.Upstreams = []*config.Upstream{search, a, b}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			p.setCachedUpstream("openai", order[0], a, "")
			p.setCachedUpstream("openai", order[1], b, "")
			res := tierRequest(p, tier)
			want := []string{"cached-a/" + order[0], "cached-b/" + order[1], "search/" + order[0]}
			if res.Code != 200 || !reflect.DeepEqual(calls.snapshot(), want) {
				t.Fatalf("status=%d attempts=%v want=%v body=%s", res.Code, calls.snapshot(), want, res.Body.String())
			}
			known := p.successfulRoutes("openai", order[0])
			if _, ok := known[pairFor(order[0], search)]; !ok {
				t.Fatal("successful discovery was not cached")
			}
		})
	}
}

func TestTierCachedSuccessSkipsHigherRankedUnverifiedModels(t *testing.T) {
	for _, tier := range []string{"auto-best", "auto-cheap"} {
		t.Run(tier, func(t *testing.T) {
			calls := &routingCalls{}
			models := []string{"mimo-v2-flash", "claude-sonnet-4.6"}
			up := calls.upstream(t, "working", models, http.StatusOK)
			p := tierGateway(t, up.BaseURL, models)
			order := p.tierWalk(tier, p.Cfg.Get().APIKeys[0])
			cachedModel := order[len(order)-1]
			p.setCachedUpstream("openai", cachedModel, p.Cfg.Get().Upstreams[0], "")
			res := tierRequest(p, tier)
			if res.Code != 200 || !reflect.DeepEqual(calls.snapshot(), []string{"working/" + cachedModel}) {
				t.Fatalf("cache did not win: status=%d calls=%v", res.Code, calls.snapshot())
			}
		})
	}
}

func TestTierSharesSuccessfulRoutesAcrossBestAndShit(t *testing.T) {
	calls := &routingCalls{}
	up := calls.upstream(t, "working", []string{"mimo-v2-flash", "claude-sonnet-4.6"}, 200)
	p := tierGateway(t, up.BaseURL, up.Models)
	if res := tierRequest(p, "mimo-v2-flash"); res.Code != 200 {
		t.Fatal(res.Body.String())
	}
	for _, tier := range []string{"auto-best", "auto-cheap"} {
		if res := tierRequest(p, tier); res.Code != 200 {
			t.Fatal(res.Body.String())
		}
	}
	if got := calls.snapshot(); !reflect.DeepEqual(got, []string{"working/mimo-v2-flash", "working/mimo-v2-flash", "working/mimo-v2-flash"}) {
		t.Fatalf("tier requests ignored successful named-model route: %v", got)
	}
}

func TestPersistedCacheRoutesRequestsAfterRestart(t *testing.T) {
	calls := &routingCalls{}
	model := "mimo-v2-flash"
	unknown := calls.upstream(t, "unknown", []string{model}, 200)
	known := calls.upstream(t, "known", []string{model}, 200)
	known.Priority = 100
	p := tierGateway(t, unknown.BaseURL, []string{model})
	if err := p.Cfg.Update(func(c *config.Config) error { c.Upstreams = []*config.Upstream{unknown, known}; return nil }); err != nil {
		t.Fatal(err)
	}
	p.setCachedUpstream("openai", model, known, "")
	reloaded, err := config.Load(p.Cfg.Path())
	if err != nil {
		t.Fatal(err)
	}
	fresh := New(reloaded, p.Store)
	t.Cleanup(fresh.CloseTestConnections)
	for _, requestModel := range []string{model, "auto-best", "auto-cheap"} {
		if res := tierRequest(fresh, requestModel); res.Code != 200 {
			t.Fatal(res.Body.String())
		}
	}
	if got := calls.snapshot(); !reflect.DeepEqual(got, []string{"known/" + model, "known/" + model, "known/" + model}) {
		t.Fatalf("persisted route did not take precedence: %v", got)
	}
}

func TestInvalidOrUnavailableCacheDoesNotReceivePriority(t *testing.T) {
	for _, reason := range []string{"expired", "changed-identity", "wrong-protocol", "deleted-key", "blocked-key", "quota", "model-failure", "client-policy", "tier-ignore"} {
		t.Run(reason, func(t *testing.T) {
			calls := &routingCalls{}
			model, alternate := "mimo-v2-flash", "claude-sonnet-4.6"
			unknown := calls.upstream(t, "unknown", []string{model, alternate}, 200)
			cached := calls.upstream(t, "cached", []string{model}, 200)
			cached.Priority, cached.AuthMode, cached.APIKeys = 100, "swap", []string{"known-key"}
			p := tierGateway(t, unknown.BaseURL, unknown.Models)
			if err := p.Cfg.Update(func(c *config.Config) error {
				c.Upstreams = []*config.Upstream{unknown, cached}
				switch reason {
				case "deleted-key":
					cached.APIKeys = []string{"replacement-key"}
				case "blocked-key":
					cached.KeyBlockedModels = map[string][]string{config.KeyFingerprint("known-key"): {model}}
				case "client-policy":
					c.APIKeys[0].AllowedModels = []string{alternate}
				case "tier-ignore":
					c.Models.TierIgnoredModels = []string{model}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			entry := &CachedUpstreamEntry{Type: "openai", Model: model, UpstreamID: cached.ID, Identity: cached.RoutingIdentity(), KeyFingerprint: config.KeyFingerprint("known-key"), CachedAt: time.Now()}
			switch reason {
			case "expired":
				entry.CachedAt = time.Now().Add(-48 * time.Hour)
			case "changed-identity":
				entry.Identity = "old-endpoint-identity"
			case "wrong-protocol":
				entry.Type = "anthropic"
			case "model-failure":
				p.Health.MarkFailure(p.Cfg.Get().Upstreams[1], model, routehealth.Model, time.Hour, "model unavailable")
			case "quota":
				p.markUpstreamKeyFailure(p.Cfg.Get().Upstreams[1], "known-key", 401, nil)
			}
			p.cachedUpstreams[upstreamCacheKey("openai", model)] = entry
			res := tierRequest(p, "auto-best")
			got := calls.snapshot()
			prefix := "unknown/"
			if reason == "expired" {
				prefix = "cached/"
			}
			if res.Code != 200 || len(got) != 1 || !strings.HasPrefix(got[0], prefix) {
				t.Fatalf("invalid cache was prioritized: status=%d calls=%v body=%s", res.Code, got, res.Body.String())
			}
		})
	}
}

func TestNamedModelStrategyKeepsCachedPoolBalanced(t *testing.T) {
	model := "mimo-v2-flash"
	p, _ := newTestGateway(t, func(c *config.Config) {

		c.Upstreams = []*config.Upstream{
			{ID: "a", Enabled: true, AuthMode: "none", BaseURL: "https://a.invalid", Models: []string{model}},
			{ID: "b", Enabled: true, AuthMode: "none", BaseURL: "https://b.invalid", Models: []string{model}},
			{ID: "unknown", Enabled: true, AuthMode: "none", BaseURL: "https://unknown.invalid", Models: []string{model}, Priority: -100},
		}
	})
	a, b := p.Cfg.Get().Upstreams[0], p.Cfg.Get().Upstreams[1]
	p.setCachedUpstream("openai", model, a, "")
	p.setCachedUpstream("openai", model, b, "")
	release := p.Health.Begin(a)
	if got := p.candidates("openai", model, true, nil); got[0].ID != "b" {
		t.Fatalf("busy cached route pinned traffic: %s", got[0].ID)
	}
	release()
	seen := map[string]bool{}
	for i := 0; i < 6; i++ {
		seen[p.candidates("openai", model, true, nil)[0].ID] = true
	}
	if !seen["a"] || !seen["b"] || seen["unknown"] {
		t.Fatalf("cached pool did not rotate fairly: %v", seen)
	}
}

func TestNamedModelStrategyDefersWildcardProviders(t *testing.T) {
	model := "mimo-v2-flash"
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{
			{ID: "wildcard", Enabled: true, AuthMode: "none", BaseURL: "https://wildcard.invalid", Models: []string{"*"}},
			{ID: "explicit", Enabled: true, AuthMode: "none", BaseURL: "https://explicit.invalid", Models: []string{model}, Priority: 100},
		}
	})
	if got := p.candidates("openai", model, true, nil); got[0].ID != "explicit" {
		t.Fatalf("speculative wildcard won: %s", got[0].ID)
	}
}
