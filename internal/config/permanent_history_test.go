package config

import (
	"testing"
	"time"
)

func TestVerifiedRouteAndKeyTimingSurviveYearsAndRestart(t *testing.T) {
	m, path := healthPersistenceManager(t)
	up := m.Get().Upstreams[0]
	old := time.Now().AddDate(-5, 0, 0)
	fp := KeyFingerprint(up.APIKeys[0])
	if err := m.Update(func(c *Config) error {
		c.CachedRoutes = []CachedRoute{{Type: "openai", Model: "model", UpstreamModel: "model", UpstreamID: up.ID, Identity: up.RoutingIdentity(), KeyFingerprint: fp, CachedAt: old, StartTiming: &RouteStartTiming{LatencyMS: 1234, Samples: 3, ObservedAt: old}}}
		c.Upstreams[0].Health = &UpstreamHealth{Identity: up.RoutingIdentity(), Status: "available", LastSuccessAt: &old, ModelPerformance: map[string]ModelPerformance{"model": {StartMS: 1234, Samples: 3, ObservedAt: old}}, KeyResponses: KeyResponseModels{"model": {fp: {Samples: []KeyResponseSample{{AttemptAt: old, ObservedAt: old, ResponseMS: 1234}}}}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	c := loaded.Get()
	if len(c.CachedRoutes) != 1 || c.CachedRoutes[0].StartTiming == nil || !c.CachedRoutes[0].CachedAt.Equal(old) || len(c.Upstreams[0].Health.KeyResponses["model"][fp].Samples) != 1 || !ValidModelPerformance(c.Upstreams[0].Health.ModelPerformance["model"], time.Now()) {
		t.Fatal("verified history expired during save or restart")
	}
	if err := loaded.RecordCachedModelRoute(c.Upstreams[0], "openai", "model", "model", fp); err != nil {
		t.Fatal(err)
	}
	first := loaded.Get().CachedRoutes[0].CachedAt
	if err := loaded.RecordCachedModelRoute(c.Upstreams[0], "openai", "model", "model", fp); err != nil {
		t.Fatal(err)
	}
	if got := loaded.Get().CachedRoutes[0]; !got.CachedAt.After(first) || got.StartTiming == nil {
		t.Fatal("immediate response did not update timestamp or discarded prior timing")
	}
}
