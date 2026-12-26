package proxy

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"aisense/internal/config"
	"aisense/internal/modelalias"
	"aisense/internal/pricing"
)

func TestTierIgnoresGPTOSSFamilyButKeepsDirectRouting(t *testing.T) {
	for _, online := range []bool{false, true} {
		for _, tier := range []string{"auto-best", "auto-cheap"} {
			t.Run(fmt.Sprintf("%s/online=%t", tier, online), func(t *testing.T) {
				up, received := tierUpstream(t)
				defer up.Close()
				models := []string{"openai/gpt-oss-20b", "openai/gpt-oss-120b", "gpt-oss-120b-ultra", "gpt-oss-20b:batch", "mimo-v2-pro"}
				p := tierGateway(t, up.URL, models)
				if err := p.Cfg.Update(func(c *config.Config) error {
					c.Models.TierIgnoredModels = []string{"gpt-oss-*"}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if online {
					prices := map[string]pricing.Entry{}
					for _, model := range models {
						price := 100.0
						if tier == "auto-cheap" {
							price = 0.001
						}
						prices[modelalias.FamilyKey(model)] = pricing.Entry{Blended: price}
					}
					prices[modelalias.FamilyKey("mimo-v2-pro")] = pricing.Entry{Blended: 1}
					cache := filepath.Join(t.TempDir(), "prices.json")
					body, _ := json.Marshal(map[string]any{"prices": prices})
					if err := os.WriteFile(cache, body, 0600); err != nil {
						t.Fatal(err)
					}
					p.Pricing = pricing.New(cache)
				}
				if got := p.tierWalk(tier, p.Cfg.Get().APIKeys[0]); !reflect.DeepEqual(got, []string{"mimo-v2-pro"}) {
					t.Fatalf("ignored models survived tier expansion: %v", got)
				}
				if res := tierRequest(p, tier); res.Code != 200 {
					t.Fatalf("eligible tier failed: status=%d body=%s", res.Code, res.Body.String())
				}
				if got := received(); !reflect.DeepEqual(got, []string{"mimo-v2-pro"}) {
					t.Fatalf("tier sent an ignored raw route: %v", got)
				}
				for _, direct := range []string{"gpt-oss-20b", "gpt-oss-120b"} {
					if res := tierRequest(p, direct); res.Code != 200 {
						t.Fatalf("direct %s was disabled: status=%d", direct, res.Code)
					}
				}
				if got := received(); len(got) != 3 || !modelalias.Matches(got[1], "gpt-oss-20b") || !modelalias.Matches(got[2], "gpt-oss-120b") {
					t.Fatalf("direct routes were not preserved: %v", got)
				}
			})
		}
	}
}

func TestTierIgnoredRawRoutesCannotHideBehindCustomAliases(t *testing.T) {
	up, received := tierUpstream(t)
	defer up.Close()
	p := tierGateway(t, up.URL, []string{"agent-model"})
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Models.TierIgnoredModels = []string{"gpt-oss-*"}
		c.Upstreams[0].ModelAliases = map[string][]string{
			"agent-model": {"openai/gpt-oss-20b", "openai/gpt-oss-120b:batch"},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, tier := range []string{"auto-best", "auto-cheap"} {
		if res := tierRequest(p, tier); res.Code != 503 {
			t.Fatalf("tier %s bypassed the raw-route list: status=%d body=%s", tier, res.Code, res.Body.String())
		}
	}
	if got := received(); len(got) != 0 {
		t.Fatalf("a custom alias forwarded ignored models: %v", got)
	}
	if res := tierRequest(p, "agent-model"); res.Code != 200 {
		t.Fatalf("direct alias request was disabled: status=%d", res.Code)
	}
	if got := received(); len(got) != 1 || !modelalias.Matches(got[0], "gpt-oss-20b") {
		t.Fatalf("direct alias no longer routes normally: %v", got)
	}
}

func TestTierWithOnlyIgnoredFamiliesFailsWithoutUpstreamCalls(t *testing.T) {
	up, received := tierUpstream(t)
	defer up.Close()
	p := tierGateway(t, up.URL, []string{"openai/gpt-oss-20b", "gpt-oss-120b", "*"})
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Models.TierIgnoredModels = []string{"gpt-oss-*"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, tier := range []string{"auto-best", "auto-cheap"} {
		if res := tierRequest(p, tier); res.Code != 503 {
			t.Fatalf("empty tier %s returned %d", tier, res.Code)
		}
	}
	if got := received(); len(got) != 0 {
		t.Fatalf("empty tier probed excluded or wildcard routes: %v", got)
	}
}
