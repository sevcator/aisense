package admin

import (
	"net/http"
	"strings"
	"testing"

	"aisense/internal/config"
)

func TestMetricsRequiresAuth(t *testing.T) {
	s, _ := testServer(t)
	w := authRequest(s, "GET", "/admin/api/metrics", "", nil)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}
}

func TestMetricsReportsKeysUpstreamsAndTokens(t *testing.T) {
	s, cfg := testServer(t)
	c := loginCookie(t, s, "")

	if err := cfg.Update(func(c *config.Config) error {
		c.Upstreams = []*config.Upstream{{ID: "up-1", Name: "Provider \"One\"", Enabled: true, BaseURL: "https://example.test/v1", Models: []string{"*"}}}
		c.APIKeys = []*config.APIKey{{ID: "key-1", Name: "team-a", Key: "sk-whatever", Enabled: true}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.Store.Add("key-1", "gpt-x", 100, 50, true)
	s.Store.Add("key-1", "gpt-x", 0, 0, false)

	w := authRequest(s, "GET", "/admin/api/metrics", "", c)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("content-type = %q", ct)
	}
	body := w.Body.String()

	for _, want := range []string{
		"aisense_requests_total 2\n",
		"aisense_request_errors_total 1\n",
		"aisense_tokens_in_total 100\n",
		"aisense_tokens_out_total 50\n",
		"aisense_keys_total{state=\"enabled\"} 1\n",
		"aisense_keys_total{state=\"disabled\"} 0\n",
		"aisense_upstreams_total{state=\"enabled\"} 1\n",
		`aisense_key_tokens_today{key="team-a"} 150` + "\n",
		// A double-quote in the upstream's own name must come through escaped,
		// not break the label syntax.
		`aisense_upstream_healthy{upstream="up-1",status=`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in body:\n%s", want, body)
		}
	}
	if strings.Contains(body, `upstream="Provider "One""`) {
		t.Fatal("unescaped quote in label broke the exposition format")
	}
}

func TestMetricLabelEscaping(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`plain`, `plain`},
		{`has "quote"`, `has \"quote\"`},
		{`back\slash`, `back\\slash`},
		{"line\nbreak", `line\nbreak`},
	} {
		if got := metricLabel(tc.in); got != tc.want {
			t.Fatalf("metricLabel(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
