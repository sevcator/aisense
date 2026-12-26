package config

import (
	"path/filepath"
	"testing"
)

func TestQueueTargetRequestsSettingPersistsAndCanBeDisabled(t *testing.T) {
	m, err := Load(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if m.Get().Routing.QueueTargetRequests {
		t.Fatal("new setting changed the legacy routing default")
	}
	for _, enabled := range []bool{true, false} {
		if err := m.Update(func(c *Config) error { c.Routing.QueueTargetRequests = enabled; return nil }); err != nil {
			t.Fatal(err)
		}
		loaded, err := Load(m.Path())
		if err != nil {
			t.Fatal(err)
		}
		if loaded.Get().Routing.QueueTargetRequests != enabled {
			t.Fatal("queue setting did not survive restart")
		}
	}
}
