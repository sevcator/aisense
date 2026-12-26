package config

import (
	"math"
	"path/filepath"
	"testing"
	"time"
)

func TestCachedRoutePersistsStartupConfidenceBeforeRefreshInterval(t *testing.T) {
	m, err := Load(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	up := &Upstream{ID: "up", Enabled: true, BaseURL: "https://example.invalid", Models: []string{"m"}, APIKeys: []string{"key", "new-key"}}
	if err := m.Update(func(c *Config) error { c.Upstreams = []*Upstream{up}; return nil }); err != nil {
		t.Fatal(err)
	}
	fingerprint := KeyFingerprint("key")
	for i := 1; i <= 3; i++ {
		if err := m.RecordCachedRoute(up, "openai", "m", fingerprint, &RouteStartTiming{LatencyMS: 2000, Samples: i, ObservedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	routes := m.Get().CachedRoutes
	if len(routes) != 1 || routes[0].StartTiming == nil || routes[0].StartTiming.Samples != 3 {
		t.Fatalf("confidence was lost to the one-minute throttle: %+v", routes)
	}
	loaded, err := Load(m.Path())
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded.Get().CachedRoutes[0].StartTiming; got == nil || got.Samples != 3 || got.LatencyMS != 2000 {
		t.Fatal(got)
	}
	old := routes[0].StartTiming
	if err := m.RecordCachedRoute(up, "openai", "m", KeyFingerprint("new-key"), &RouteStartTiming{LatencyMS: 3000, Samples: 4, ObservedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if old.Samples != 3 || old.LatencyMS != 2000 {
		t.Fatal("published snapshot was mutated")
	}
	updated := m.Get().CachedRoutes
	if len(updated) != 2 || updated[0].KeyFingerprint != fingerprint || updated[1].KeyFingerprint != KeyFingerprint("new-key") {
		t.Fatal("successful credentials were not retained separately")
	}
	if !updated[1].CachedAt.After(updated[0].CachedAt) {
		t.Fatal("newer credential proof did not receive a later timestamp")
	}
}

func TestInvalidCachedStartupTimingIsDiscardedWithoutDeletingRoute(t *testing.T) {
	for _, timing := range []*RouteStartTiming{
		{LatencyMS: math.NaN(), Samples: 3, ObservedAt: time.Now()},
		{LatencyMS: math.Inf(1), Samples: 3, ObservedAt: time.Now()},
		{LatencyMS: -1, Samples: 3, ObservedAt: time.Now()},
		{LatencyMS: 301000, Samples: 3, ObservedAt: time.Now()},
		{LatencyMS: 1000, Samples: 0, ObservedAt: time.Now()},
		{LatencyMS: 1000, Samples: 3, ObservedAt: time.Now().Add(time.Hour)},
		{LatencyMS: 1000, Samples: 3, ObservedAt: time.Now(), RecentMaxMS: math.NaN()},
		{LatencyMS: 1000, Samples: 3, ObservedAt: time.Now(), RecentMaxMS: math.Inf(1)},
		{LatencyMS: 1000, Samples: 3, ObservedAt: time.Now(), RecentMaxMS: -1},
		{LatencyMS: 1000, Samples: 3, ObservedAt: time.Now(), RecentMaxMS: 301000},
	} {
		up := &Upstream{ID: "up", Enabled: true, BaseURL: "https://example.invalid", Models: []string{"m"}}
		c := Default()
		c.Upstreams = []*Upstream{up}
		c.CachedRoutes = []CachedRoute{{Type: "openai", Model: "m", UpstreamID: up.ID, Identity: up.RoutingIdentity(), CachedAt: time.Now(), StartTiming: timing}}
		normalizeCachedRoutes(c)
		if len(c.CachedRoutes) != 1 || c.CachedRoutes[0].StartTiming != nil {
			t.Fatal("invalid estimate survived or valid route was deleted")
		}
	}
}

func TestNewSlowStartupPersistsBeforeRefreshInterval(t *testing.T) {
	m, err := Load(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	up := &Upstream{ID: "up", Enabled: true, BaseURL: "https://example.invalid", Models: []string{"m"}}
	if err := m.Update(func(c *Config) error { c.Upstreams = []*Upstream{up}; return nil }); err != nil {
		t.Fatal(err)
	}
	for _, peak := range []float64{1000, 20000} {
		if err := m.RecordCachedRoute(up, "openai", "m", "", &RouteStartTiming{LatencyMS: 1000, Samples: 6, ObservedAt: time.Now(), RecentMaxMS: peak}); err != nil {
			t.Fatal(err)
		}
	}
	loaded, err := Load(m.Path())
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded.Get().CachedRoutes[0].StartTiming; got == nil || got.RecentMaxMS != 20000 {
		t.Fatalf("recent slow start was discarded by config-write throttle: %+v", got)
	}
}
