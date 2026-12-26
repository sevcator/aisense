package config

import (
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"
)

func invalidKeyManager(t *testing.T) (*Manager, *Upstream) {
	t.Helper()
	m, err := Load(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	err = m.Update(func(c *Config) error {
		c.Routing.RemoveInvalidKeys = true
		up := &Upstream{ID: "up", Enabled: true, BaseURL: "https://fixture.invalid/v1", AuthMode: "swap", APIKeys: []string{"bad", "good"}, Models: []string{"m"}, KeyBlockedModels: map[string][]string{KeyFingerprint("bad"): {"x"}}}
		c.Upstreams = []*Upstream{up}
		for _, key := range up.APIKeys {
			c.CachedRoutes = append(c.CachedRoutes, CachedRoute{Type: "openai", Model: "m", UpstreamModel: "m", UpstreamID: up.ID, Identity: up.RoutingIdentity(), KeyFingerprint: KeyFingerprint(key), CachedAt: time.Now()})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return m, m.Get().Upstreams[0]
}

func TestRemoveInvalidUpstreamKeyPersistsOnlyTheRejectedCredential(t *testing.T) {
	m, before := invalidKeyManager(t)
	oldSnapshot := m.Get()
	oldRoutes := append([]CachedRoute(nil), oldSnapshot.CachedRoutes...)
	removed, err := m.RemoveInvalidUpstreamKey(before, "bad")
	if err != nil || !removed {
		t.Fatalf("remove=%v err=%v", removed, err)
	}
	if !reflect.DeepEqual(before.APIKeys, []string{"bad", "good"}) {
		t.Fatal("published snapshot was mutated")
	}
	if !reflect.DeepEqual(oldRoutes, oldSnapshot.CachedRoutes) {
		t.Fatal("route snapshot changed")
	}
	reloaded, err := Load(m.Path())
	if err != nil {
		t.Fatal(err)
	}
	up := reloaded.Get().Upstreams[0]
	if !up.Enabled || !reflect.DeepEqual(up.APIKeys, []string{"good"}) || len(up.KeyBlockedModels[KeyFingerprint("bad")]) != 0 {
		t.Fatal("cleanup changed a healthy key or kept rejected-key policy")
	}
	if len(reloaded.Get().CachedRoutes) != 1 || reloaded.Get().CachedRoutes[0].KeyFingerprint != KeyFingerprint("good") {
		t.Fatal("rejected-key cache survived or another key lost its proof")
	}
}

func TestRemoveInvalidUpstreamKeyDisablesAnEmptySwapPool(t *testing.T) {
	m, up := invalidKeyManager(t)
	if _, err := m.RemoveInvalidUpstreamKey(up, "bad"); err != nil {
		t.Fatal(err)
	}
	removed, err := m.RemoveInvalidUpstreamKey(up, "good")
	if err != nil || !removed {
		t.Fatal("last invalid key was not removed", err)
	}
	current := m.Get().Upstreams[0]
	if current.Enabled || len(current.APIKeys) != 0 || current.AuthMode != "swap" || current.BaseURL != up.BaseURL {
		t.Fatal("empty pool must retain endpoint metadata, stay swap-auth and be disabled")
	}
}

func TestInvalidKeyCleanupRespectsSettingsAndEndpointEdits(t *testing.T) {
	for _, change := range []string{"setting-off", "disabled", "endpoint", "auth", "already-removed"} {
		t.Run(change, func(t *testing.T) {
			m, before := invalidKeyManager(t)
			if err := m.Update(func(c *Config) error {
				switch change {
				case "setting-off":
					c.Routing.RemoveInvalidKeys = false
				case "disabled":
					c.Upstreams[0].Enabled = false
				case "endpoint":
					c.Upstreams[0].BaseURL = "https://edited.invalid"
				case "auth":
					c.Upstreams[0].AuthMode = "passthrough"
				case "already-removed":
					c.Upstreams[0].APIKeys = []string{"good"}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if removed, err := m.RemoveInvalidUpstreamKey(before, "bad"); removed || err != nil {
				t.Fatalf("stale evidence changed configuration: removed=%v err=%v", removed, err)
			}
		})
	}
}

func TestConcurrentInvalidKeyCleanupPreservesNewCredentials(t *testing.T) {
	m, before := invalidKeyManager(t)
	if err := m.Update(func(c *Config) error { c.Upstreams[0].APIKeys = append(c.Upstreams[0].APIKeys, "new"); return nil }); err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	for i := 0; i < 8; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if _, err := m.RemoveInvalidUpstreamKey(before, "bad"); err != nil {
				t.Error(err)
			}
		}()
	}
	workers.Wait()
	if !reflect.DeepEqual(m.Get().Upstreams[0].APIKeys, []string{"good", "new"}) {
		t.Fatal("concurrent cleanup resurrected a removed key or lost a newly added key")
	}
}
