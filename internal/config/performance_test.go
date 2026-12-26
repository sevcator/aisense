package config

import (
	"math"
	"os"
	"testing"
	"time"
)

func TestPerformanceRejectsStaleIdentityAndOlderObservations(t *testing.T) {
	m, _ := healthPersistenceManager(t)
	up := m.Get().Upstreams[0]
	now := time.Now()
	snapshot := map[string]UpstreamPerformance{up.ID: {Identity: up.RoutingIdentity(), Models: map[string]ModelPerformance{"model": {StartMS: 500, Samples: 2, ObservedAt: now}}}}
	if err := m.SavePerformance(snapshot); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(m.Path())
	if err != nil {
		t.Fatal(err)
	}
	older := snapshot[up.ID]
	older.Models["model"] = ModelPerformance{StartMS: 9000, Samples: 1, ObservedAt: now.Add(-time.Minute)}
	if err := m.SavePerformance(snapshot); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(m.Path())
	if string(before) != string(after) {
		t.Fatal("older observation overwrote newer timing")
	}
	if err := m.Update(func(c *Config) error { c.Upstreams[0].BaseURL = "https://edited.invalid"; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := m.SavePerformance(snapshot); err != nil {
		t.Fatal(err)
	}
	if h := m.Get().Upstreams[0].Health; h != nil && len(h.ModelPerformance) > 0 {
		t.Fatal("old identity trained edited endpoint")
	}
}

func TestPerformanceBoundsAndAge(t *testing.T) {
	now := time.Now()
	valid := ModelPerformance{StartMS: 100, ActionMS: 300, ReasoningMS: 200, Samples: 1, ObservedAt: now}
	if !ValidModelPerformance(valid, now) {
		t.Fatal("valid timing rejected")
	}
	for _, edit := range []func(*ModelPerformance){
		func(p *ModelPerformance) { p.StartMS = math.NaN() },
		func(p *ModelPerformance) { p.ActionMS = math.Inf(1) },
		func(p *ModelPerformance) { p.RecentMaxMS = math.NaN() },
		func(p *ModelPerformance) { p.StartMS = 300001 },
		func(p *ModelPerformance) { p.Samples = 0 },
		func(p *ModelPerformance) { p.ObservedAt = now.Add(time.Second) },
		func(p *ModelPerformance) { p.ReasoningMS = 10 },
	} {
		p := valid
		edit(&p)
		if ValidModelPerformance(p, now) {
			t.Fatalf("invalid timing accepted: %+v", p)
		}
	}
}
