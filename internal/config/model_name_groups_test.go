package config

import (
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestAutomaticModelGroupingSurvivesReloadWithoutLosingSuccessfulRoutes(t *testing.T) {
	m, err := Load(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	raw := "opencode/glm-5.3-flash:free"
	if err := m.Update(func(c *Config) error {
		up := &Upstream{ID: "up", Enabled: true, BaseURL: "https://fixture.invalid/v1", AuthMode: "swap", APIKeys: []string{"fixture"}, Models: []string{"glm-5.3-flash-free"}, ModelAliases: map[string][]string{"glm-5.3-flash-free": {raw}}}
		c.Upstreams = []*Upstream{up}
		c.CachedRoutes = []CachedRoute{{Type: "openai", Model: "glm-5.3-flash-free", UpstreamModel: raw, UpstreamID: up.ID, Identity: up.RoutingIdentity(), KeyFingerprint: KeyFingerprint("fixture"), CachedAt: time.Now(), StartTiming: &RouteStartTiming{LatencyMS: 125, Samples: 2, ObservedAt: time.Now()}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Load(m.Path())
	if err != nil {
		t.Fatal(err)
	}
	cfg := reloaded.Get()
	up := cfg.Upstreams[0]
	if !slices.Equal(up.Models, []string{"glm-5.3-flash"}) || !slices.Equal(up.ModelAliases["glm-5.3-flash"], []string{raw}) || !slices.Equal(up.APIKeys, []string{"fixture"}) {
		t.Fatal("reload lost raw routes or credentials")
	}
	if len(cfg.CachedRoutes) != 1 {
		t.Fatal("name cleanup removed verified route history")
	}
	route := cfg.CachedRoutes[0]
	if route.Model != "glm-5.3-flash" || route.UpstreamModel != raw || route.KeyFingerprint != KeyFingerprint("fixture") || route.StartTiming == nil || route.StartTiming.LatencyMS != 125 {
		t.Fatal("verified route identity, raw model or timing changed")
	}
}
