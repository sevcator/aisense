package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestVariantDefaultsAndRoundTrip(t *testing.T) {
	for _, input := range []string{`{}`, `{"models":{}}`, `{"models":{"fast_mode":true}}`, `{"models":{"reasoning_variants":false,"prefer_other_variants":true}}`} {
		var c Config
		if err := json.Unmarshal([]byte(input), &c); err != nil {
			t.Fatal(err)
		}
		o := c.Models.VariantOptions()
		if o.Reasoning == o.Other {
			t.Fatalf("defaults: %s %+v", input, o)
		}
		data, _ := json.Marshal(c)
		var next Config
		if err := json.Unmarshal(data, &next); err != nil {
			t.Fatal(err)
		}
		if !next.Models.VariantOptions().Equal(o) {
			t.Fatal("round trip lost options")
		}
	}
}

func TestTextMatchPercentageDefaultsValidatesAndPersists(t *testing.T) {
	if got := Default().Models.TextMatchPercentage; got != 95 {
		t.Fatalf("default text match percentage = %d, want 95", got)
	}
	if err := (ModelsCfg{TextMatchPercentage: 90}).Validate(); err != nil {
		t.Fatal(err)
	}
	if err := (ModelsCfg{TextMatchPercentage: 100}).Validate(); err != nil {
		t.Fatal(err)
	}
	for _, value := range []int{89, 101} {
		if err := (ModelsCfg{TextMatchPercentage: value}).Validate(); err == nil {
			t.Fatalf("accepted text match percentage %d", value)
		}
	}

	legacyPath := filepath.Join(t.TempDir(), "legacy.json")
	if err := os.WriteFile(legacyPath, []byte(`{"models":{"variant_levels":[]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	legacy, err := Load(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := legacy.Get().Models.EffectiveTextMatchPercentage(); got != 95 {
		t.Fatalf("legacy text match percentage = %d, want 95", got)
	}

	path := filepath.Join(t.TempDir(), "config.json")
	manager, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Update(func(c *Config) error {
		c.Models.TextMatchPercentage = 90
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Get().Models.VariantOptions().EffectiveTextMatchPercentage(); got != 90 {
		t.Fatalf("persisted text match percentage = %d, want 90", got)
	}
}
