package config

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestDefaultRoutingUsesTenSecondResponseStartLimit(t *testing.T) {
	if got := DefaultRouting().RequestStartTimeoutSeconds; got != 10 {
		t.Fatalf("default request-start timeout = %d, want 10 seconds", got)
	}
}

func TestLegacyRoutingConfigurationGetsBoundedParallelDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"routing":{"response_start_timeout_seconds":20,"request_start_timeout_seconds":120,"upstream_cache_ttl_hours":24,"sticky_upstream_ttl_hours":24}}`), 0600); err != nil {
		t.Fatal(err)
	}
	m, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Get().Routing; got.ParallelUpstreams != 2 || got.ParallelDelayMS != 750 {
		t.Fatalf("invalid migrated defaults: %+v", got)
	}
}

func TestReadOnlyConfigurationExportsPreserveParallelDefaults(t *testing.T) {
	for name, read := range map[string]func(string) ([]byte, error){"read": ReadFile, "export": ExportFile} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			legacy := []byte(`{"routing":{"response_start_timeout_seconds":20,"request_start_timeout_seconds":120,"upstream_cache_ttl_hours":24,"sticky_upstream_ttl_hours":24}}`)
			if err := os.WriteFile(path, legacy, 0600); err != nil {
				t.Fatal(err)
			}
			data, err := read(path)
			if err != nil {
				t.Fatal(err)
			}
			var exported Config
			if err := json.Unmarshal(data, &exported); err != nil {
				t.Fatal(err)
			}
			if err := exported.Routing.Validate(); err != nil {
				t.Fatalf("read-only export lost routing defaults: %v", err)
			}
			if exported.Routing.ParallelUpstreams != 2 || exported.Routing.ParallelDelayMS != 750 {
				t.Fatalf("unexpected routing defaults: %+v", exported.Routing)
			}
			unchanged, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(legacy, unchanged) {
				t.Fatal("read-only operation changed the original configuration")
			}
		})
	}
}

func TestParallelRoutingLimitsValidateAndCanBeDisabled(t *testing.T) {
	for _, value := range []int{-1, 0, 5, 100} {
		c := DefaultRouting()
		c.ParallelUpstreams = value
		if c.Validate() == nil {
			t.Fatalf("accepted parallel limit %d", value)
		}
	}
	for _, value := range []int{-1, 0, 49, 5001} {
		c := DefaultRouting()
		c.ParallelDelayMS = value
		if c.Validate() == nil {
			t.Fatalf("accepted parallel delay %d", value)
		}
	}
	c := DefaultRouting()
	c.ParallelUpstreams = 1
	if err := c.Validate(); err != nil {
		t.Fatal("sequential routing must remain supported", err)
	}
}
