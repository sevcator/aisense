package config

import (
	"path/filepath"
	"slices"
	"testing"
)

func TestTierIgnoredModels(t *testing.T) {
	cfg := ModelsCfg{TierIgnoredModels: []string{"  OPENAI/GPT-OSS-*  ", "vendor/glm-5.3", ""}}
	for _, name := range []string{
		"gpt-oss-20b", "openai/gpt-oss-120b", "ag/openai/GPT-OSS-20B",
		"gpt-oss:120b", "gpt_oss_20b", "gptoss20b", "gpt-oss-120b-250805",
		"openai/gpt-oss-120b:batch", "gpt-oss-20b-thinking", "gpt-oss-120b-ultra",
		"gpt-oss-safeguard-20b", "glm-5.3", "zai/GLM-5.3-thinking",
	} {
		if !cfg.IgnoredForTiers(name) {
			t.Errorf("ignored model %q escaped the list", name)
		}
	}
	for _, name := range []string{"gpt-5.6-sol", "glm-5.3-flash", "glm-5.2", "mimo-v2-pro", "oss-20b", ""} {
		if cfg.IgnoredForTiers(name) {
			t.Errorf("unrelated model %q was excluded", name)
		}
	}
	for _, empty := range []ModelsCfg{{}, {TierIgnoredModels: []string{}}, {TierIgnoredModels: []string{"", "  "}}} {
		if empty.IgnoredForTiers("gpt-oss-20b") {
			t.Fatal("an empty ignore list must not change routing")
		}
	}
	if (ModelsCfg{TierIgnoredModels: []string{"gpt-oss-20b"}}).IgnoredForTiers("gpt-oss-120b") {
		t.Fatal("an exact size must not exclude another size")
	}
	if !(ModelsCfg{TierIgnoredModels: []string{"*"}}).IgnoredForTiers("mimo-v2") {
		t.Fatal("* must support explicitly disabling all automatic choices")
	}
}

func TestTierIgnoredModelsPersistAcrossUnrelatedSaves(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.json")
	m, err := Load(file)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"gpt-oss-*", "glm-5.3"}
	if err := m.Update(func(c *Config) error {
		c.Models.TierIgnoredModels = want
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.Update(func(c *Config) error {
		c.Models.FastMode = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Load(file)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(reloaded.Get().Models.TierIgnoredModels, want) {
		t.Fatal("an unrelated settings save discarded the ignore list")
	}
}

func TestAgentTierDecisionDefaultOverridesAndPriority(t *testing.T) {
	cfg := ModelsCfg{}
	if ok, _ := cfg.AgentTierDecision("mistral-nemo"); ok {
		t.Fatal("strict agent filtering must be enabled when absent")
	}
	if ok, _ := cfg.AgentTierDecision("mimo-v2-flash"); !ok {
		t.Fatal("a known agent profile should be admitted by default")
	}
	cfg.TierAgentAllowModels = []string{"vendor/my-verified-coder*", "gpt-oss-*", "text-embedding-*"}
	if ok, why := cfg.AgentTierDecision("my-verified-coder-high"); !ok || why != "operator_approved" {
		t.Fatalf("manual admission failed: %t %s", ok, why)
	}
	cfg.TierIgnoredModels = []string{"gpt-oss-*"}
	if ok, _ := cfg.AgentTierDecision("gpt-oss-120b"); ok {
		t.Fatal("manual admission must not override the ignore list")
	}
	if ok, _ := cfg.AgentTierDecision("text-embedding-v3"); ok {
		t.Fatal("a manual pattern must not turn an embedding model into a chat model")
	}
	disabled := false
	cfg.TierAgentFilter = &disabled
	if ok, _ := cfg.AgentTierDecision("mistral-nemo"); !ok {
		t.Fatal("an explicit false must disable the profile gate")
	}
	if ok, _ := cfg.AgentTierDecision("gpt-oss-120b"); ok {
		t.Fatal("disabling the gate must not override operator exclusions")
	}
}
