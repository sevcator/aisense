package admin

import "testing"

func TestTrace(t *testing.T) {
	cases := []string{
		"Base URL: https://gpt.qt.cool/v1\nAPI Key: sk-user-example0000000000000000000000",
		"Base URL: https://api.z.ai/api/coding/paas/v4\nAPI Key: 00000000000000000000000000000000.exampleToken0000",
		"API Key: sk-example-key",
		"API Key: -F-example_test_key_0000",
		"API Key: sk-cp-example0000000000000000000000000000000000000000000000000000000000000000",
		"API Key: sk-ws-H.EXAMPLE.0000.EXAMPLE_SIGNATURE_PAYLOAD_000000000000000000000000000000",
		"API Key: sk-sp-H.EXAMPLE.0000.EXAMPLE_SIGNATURE_PAYLOAD_000000000000000000000000000000",
		"API Key: tp-example0000000000000000000000000000000000000000",
		"API Key: ah-0000000000000000000000000000000000000000000000000000000000000000",
		"API Key: fw_example0000000000000000",
		"API Key: hf_example_redacted_token",
		"API Key: sk-00000000000000000000000000000000",
		"API Key: 00000000000000000000000000000000",
	}
	for i, c := range cases {
		k, explicit, ok := parseImportKey(c)
		t.Logf("case %d: explicit=%v ok=%v key=%q\n  raw=%q", i, explicit, ok, k, c)
	}
	full := parseUpstreamImports("Base URL: https://a.com/v1\nAPI Key: sk-test123\nModels (2): a, b\n\n#2\nBase URL: https://b.com/v1\nAPI Key: 9b09.test.5iX\nModels (2): x, y")
	t.Logf("FULL upstreams=%d skipped=%d", len(full.Upstreams), len(full.Skipped))
	for _, s := range full.Skipped {
		t.Logf("  skip entry=%d %q", s.Entry, s.Reason)
	}
	for _, up := range full.Upstreams {
		t.Logf("  up %s keys=%v models=%v", up.BaseURL, up.APIKeys, up.Models)
	}
	mini := parseUpstreamImports("Base URL: https://a.com/v1\nAPI Key: sk-test123\nBase URL: https://b.com/v1\nAPI Key: 9b09.test.5iX")
	t.Logf("MINI upstreams=%d skipped=%d", len(mini.Upstreams), len(mini.Skipped))
	for _, s := range mini.Skipped {
		t.Logf("  skip entry=%d %q", s.Entry, s.Reason)
	}
	marker := parseUpstreamImports("#1\nBase URL: https://a.com/v1\nAPI Key: sk-test123\n\n#2\nBase URL: https://b.com/v1\nAPI Key: 9b09.x")
	t.Logf("MARKER upstreams=%d skipped=%d", len(marker.Upstreams), len(marker.Skipped))
	for _, s := range marker.Skipped {
		t.Logf("  skip entry=%d %q", s.Entry, s.Reason)
	}
	for _, up := range marker.Upstreams {
		t.Logf("  up %s keys=%v", up.BaseURL, up.APIKeys)
	}
	nolabel := parseUpstreamImports("https://a.com/v1\nsk-test123\nhttps://b.com/v1\n9b09.x")
	t.Logf("NOLABEL upstreams=%d skipped=%d", len(nolabel.Upstreams), len(nolabel.Skipped))
	for _, s := range nolabel.Skipped {
		t.Logf("  skip entry=%d %q", s.Entry, s.Reason)
	}
	nolabel2 := parseUpstreamImports("Base URL: https://a.com/v1\nAPI Key: sk-test123\nBase URL: https://b.com/v1\nAPI Key: 9b09.x")
	t.Logf("NOLABEL2 upstreams=%d skipped=%d", len(nolabel2.Upstreams), len(nolabel2.Skipped))
	for _, s := range nolabel2.Skipped {
		t.Logf("  skip entry=%d %q", s.Entry, s.Reason)
	}
	nolabel3 := parseUpstreamImports("Base URL: https://a.com/v1\nAPI Key: sk-test123\n#2\nBase URL: https://b.com/v1\nAPI Key: 9b09.x")
	t.Logf("NOLABEL3 upstreams=%d skipped=%d", len(nolabel3.Upstreams), len(nolabel3.Skipped))
	for _, s := range nolabel3.Skipped {
		t.Logf("  skip entry=%d %q", s.Entry, s.Reason)
	}
	models := parseUpstreamImports("Base URL: https://a.com/v1\nAPI Key: sk-test123\nModels (2): a, b\nBase URL: https://b.com/v1\nAPI Key: 9b09.x")
	t.Logf("MODELS upstreams=%d skipped=%d", len(models.Upstreams), len(models.Skipped))
	for _, s := range models.Skipped {
		t.Logf("  skip entry=%d %q", s.Entry, s.Reason)
	}
	for _, up := range models.Upstreams {
		t.Logf("  up %s keys=%v models=%v", up.BaseURL, up.APIKeys, up.Models)
	}
}
