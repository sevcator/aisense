package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aisense/internal/config"
)

func TestRecentSlowCachedStartupSurvivesRestartAndStreamsWithoutCatalogFallback(t *testing.T) {
	var realCalls, catalogCalls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		realCalls.Add(1)
		io.Copy(io.Discard, r.Body)
		select {
		case <-time.After(6 * time.Second):
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, openaiStream)
	}))
	defer api.Close()
	catalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		catalogCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, openaiReply)
	}))
	defer catalog.Close()
	up := &config.Upstream{AuthMode: "none", ID: "cached", Enabled: true, BaseURL: api.URL, Models: []string{"m"}}
	p := protocolGateway(t, up, &config.Upstream{AuthMode: "none", ID: "unknown", Enabled: true, BaseURL: catalog.URL, Models: []string{"m"}})
	useMeasuredRouting(t, p) // this test specifically exercises the cached-first policy
	if err := p.Cfg.RecordCachedRoute(up, "openai", "m", "", &config.RouteStartTiming{LatencyMS: 1000, Samples: 6, ObservedAt: time.Now(), RecentMaxMS: 6000}); err != nil {
		t.Fatal(err)
	}
	reloaded, err := config.Load(p.Cfg.Path())
	if err != nil {
		t.Fatal(err)
	}
	fresh := New(reloaded, p.Store)
	t.Cleanup(fresh.CloseTestConnections)
	w := protocolRequest(fresh, "openai", `{"model":"m","stream":true,"messages":[{"role":"user","content":"hello"}]}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "[DONE]") || realCalls.Load() != 1 || catalogCalls.Load() != 0 {
		t.Fatalf("recent slow cached route lost: status=%d cached=%d catalog=%d", w.Code, realCalls.Load(), catalogCalls.Load())
	}
}

func TestSmallSlowModelDoesNotPersistAnEndpointOutage(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
		}
	}))
	defer slow.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, openaiReply)
	}))
	defer good.Close()
	up := &config.Upstream{AuthMode: "none", ID: "slow", Enabled: true, BaseURL: slow.URL, Models: []string{"m", "other"}}
	p := protocolGateway(t, up, &config.Upstream{AuthMode: "none", ID: "good", Enabled: true, BaseURL: good.URL, Models: []string{"m"}})
	p.setCachedUpstream("openai", "m", up, "")
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Routing.ResponseStartTimeoutSeconds = 1

		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := protocolRequest(p, "openai", `{"model":"m","messages":[{"role":"user","content":"hello"}]}`)
	if w.Code != 200 {
		t.Fatalf("failed to switch away from slow model: %d", w.Code)
	}
	current := p.Cfg.Get().Upstreams[0]
	if p.Health.FailureRank(current, "other") != 0 || p.Health.FailureRank(current, "m") != 1 {
		t.Fatal("one slow start persisted a whole-endpoint outage or penalized another model")
	}
	if len(p.Cfg.Get().CachedRoutes) != 2 {
		t.Fatal("slow-start timeout erased a verified cached pair")
	}
	if health := p.Health.Snapshot([]*config.Upstream{current})[0]; len(health.UnavailableModels) != 1 || time.Until(health.UnavailableModels[0].CooldownUntil) < 110*time.Second {
		t.Fatalf("short model rest would expire before a two-minute client retry: %+v", health)
	}
}
