package admin

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aisense/internal/config"
)

type catalogRuntimeFixture struct {
	mu           sync.Mutex
	ids          []string
	active, peak atomic.Int32
	delay        time.Duration
}

func (*catalogRuntimeFixture) UsedModels() []string                { return nil }
func (*catalogRuntimeFixture) CachedUpstreams() []CachedRouteEntry { return nil }
func (p *catalogRuntimeFixture) TestRequest(ctx context.Context, up *config.Upstream, key, op string, body []byte) (*http.Response, error) {
	if op != "models" || len(body) != 0 {
		return nil, fmt.Errorf("discovery unexpectedly requested inference")
	}
	p.mu.Lock()
	p.ids = append(p.ids, up.ID)
	p.mu.Unlock()
	n := p.active.Add(1)
	defer p.active.Add(-1)
	for old := p.peak.Load(); n > old && !p.peak.CompareAndSwap(old, n); old = p.peak.Load() {
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(p.delay):
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"vendor/mimo-v2-flash"}]}`)), Header: http.Header{}}, nil
}

func TestProxyCatalogDiscoveryUsesBoundedParallelRuntimeAndDoesNotWarmInference(t *testing.T) {
	s, cfg := testServer(t)
	runtime := &catalogRuntimeFixture{delay: 30 * time.Millisecond}
	s.Proxy = runtime
	if err := cfg.Update(func(c *config.Config) error {
		c.ModelDiscovery.Parallelism = 2
		for i := 0; i < 6; i++ {
			c.Upstreams = append(c.Upstreams, &config.Upstream{ID: fmt.Sprintf("up-%d", i), BaseURL: fmt.Sprintf("https://endpoint-%d.invalid/v1", i), Enabled: true, UseProxy: true, AuthMode: "none", Models: []string{"kept"}})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	summary, err := s.refreshUpstreamModels(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Updated != 6 || runtime.peak.Load() != 2 {
		t.Fatalf("proxy catalogs skipped or worker limit ignored: updated=%d peak=%d", summary.Updated, runtime.peak.Load())
	}
	for _, up := range cfg.Get().Upstreams {
		if len(up.Models) != 1 || up.Models[0] != "mimo-v2-flash" {
			t.Fatalf("runtime model aliases not normalized: %v", up.Models)
		}
		if timings := s.healthManager().ModelTimings(up); len(timings) != 0 {
			t.Fatal("a catalog was counted as successful inference")
		}
	}
	if len(cfg.Get().CachedRoutes) != 0 {
		t.Fatal("GET models warmed verified route cache")
	}
}

func TestDiscoveryStartsUntouchedEndpointsBeforeRecentCatalogs(t *testing.T) {
	s, cfg := testServer(t)
	runtime := &catalogRuntimeFixture{}
	s.Proxy = runtime
	if err := cfg.Update(func(c *config.Config) error {
		c.ModelDiscovery.Parallelism = 1
		c.Upstreams = []*config.Upstream{{ID: "a-recent", BaseURL: "https://recent.invalid/v1", Enabled: true, UseProxy: true, AuthMode: "none", ModelsRefreshedAt: time.Now()}, {ID: "z-untouched", BaseURL: "https://untouched.invalid/v1", Enabled: true, UseProxy: true, AuthMode: "none"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.refreshUpstreamModels(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if len(runtime.ids) != 2 || runtime.ids[0] != "z-untouched" {
		t.Fatalf("untouched endpoint did not receive its turn: %v", runtime.ids)
	}
}

func TestDiscoveryTelemetryChangesDoNotInvalidateCatalogOrClearRestrictions(t *testing.T) {
	s, cfg := testServer(t)
	if err := cfg.Update(func(c *config.Config) error {
		c.Upstreams = []*config.Upstream{{ID: "up", BaseURL: "https://example.invalid/v1", Enabled: true, AuthMode: "none", Models: []string{"old"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	snapshot := cfg.Get()
	up := snapshot.Upstreams[0]
	if err := cfg.ObserveUpstreamHealth(up, false); err != nil {
		t.Fatal(err)
	}
	results := map[string]modelRefreshResult{"up": {models: []string{"mimo-v2-flash"}, selectedBase: up.BaseURL}}
	if n, err := s.commitModelResults(snapshot, false, results); err != nil || n == 0 {
		t.Fatalf("live telemetry rejected valid catalog: %d %v", n, err)
	}
	got := cfg.Get().Upstreams[0]
	if got.Health == nil || got.Health.Status != "unavailable" {
		t.Fatal("catalog refresh cleared live health or restrictions")
	}
}

func TestPartialProxyCatalogPreservesOtherCredentialRoutes(t *testing.T) {
	s, cfg := testServer(t)
	runtime := &catalogRuntimeFixture{}
	s.Proxy = runtime
	if err := cfg.Update(func(c *config.Config) error {
		c.Upstreams = []*config.Upstream{{ID: "up", BaseURL: "https://example.invalid/v1", Enabled: true, UseProxy: true, APIKeys: []string{"first", "second"}, Models: []string{"claude-sonnet-4.6"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.refreshUpstreamModels(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	models := strings.Join(cfg.Get().Upstreams[0].Models, ",")
	if !strings.Contains(models, "claude-sonnet-4.6") || !strings.Contains(models, "mimo-v2-flash") {
		t.Fatalf("a partial pooled-key catalog erased another credential's routes: %s", models)
	}
	if len(runtime.ids) != 1 {
		t.Fatal("one endpoint consumed the catalog budget across its full key pool")
	}
}
