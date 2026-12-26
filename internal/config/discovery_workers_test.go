package config

import (
	"path/filepath"
	"testing"
)

func TestCatalogDiscoveryDefaultsOnAndExplicitDisablePersists(t *testing.T) {
	m, err := Load(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !m.Get().ModelDiscovery.Enabled || m.Get().ModelDiscovery.Workers() != 8 {
		t.Fatal("ordinary Auto Discovery is not enabled by default")
	}
	if err := m.Update(func(c *Config) error { c.ModelDiscovery.Enabled = false; c.ModelDiscovery.Parallelism = 2; return nil }); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Load(m.Path())
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Get().ModelDiscovery.Enabled || reloaded.Get().ModelDiscovery.Workers() != 2 {
		t.Fatal("explicit discovery setting was overwritten")
	}
	if (ModelDiscoveryCfg{Parallelism: 1000}).Workers() != 32 {
		t.Fatal("discovery concurrency was not bounded")
	}
}
