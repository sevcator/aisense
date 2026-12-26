package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"aisense/internal/config"
)

type trackingBody struct {
	readBytes int
}

func (b *trackingBody) Read(p []byte) (int, error) {
	b.readBytes += len(p)
	return 0, io.EOF
}

func (b *trackingBody) Close() error { return nil }

func TestUnauthenticatedRequestDoesNotReadBody(t *testing.T) {
	manager, err := config.Load(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Update(func(c *config.Config) error {
		c.APIKeys = []*config.APIKey{{ID: "k1", Name: "client", Key: "valid-key", Enabled: true}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	p := New(manager, nil)
	body := &trackingBody{}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", body)
	rec := httptest.NewRecorder()

	p.ServeOpenAI(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if body.readBytes != 0 {
		t.Fatalf("unauthenticated request read %d bytes from body, want 0", body.readBytes)
	}
}

func TestGenericScriptUserAgentNormalizedToSDK(t *testing.T) {
	manager, err := config.Load(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	p := New(manager, nil)
	up := &config.Upstream{ID: "up-cf", Enabled: true, BaseURL: "https://example.invalid/v1", AuthMode: "swap"}

	for _, ua := range []string{"Python-urllib/3.13", "curl/8.5.0", "Go-http-client/1.1", "Wget/1.21.4"} {
		in := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
		in.Header.Set("User-Agent", ua)
		out, err := p.buildUpstreamRequest(up, "openai", in, []byte(`{"model":"m"}`), "https://example.invalid/v1/chat/completions", "k", nil)
		if err != nil {
			t.Fatalf("buildUpstreamRequest(%q): %v", ua, err)
		}
		if got := out.Header.Get("User-Agent"); got != "OpenAI/Python 1.99.0" {
			t.Fatalf("User-Agent for %q = %q, want OpenAI/Python 1.99.0", ua, got)
		}
	}

	// Custom / SDK User-Agents must still pass through unchanged.
	for _, ua := range []string{"OpenAI/Python 2.54.0", "test-agent/1.0"} {
		in := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
		in.Header.Set("User-Agent", ua)
		out, err := p.buildUpstreamRequest(up, "openai", in, []byte(`{"model":"m"}`), "https://example.invalid/v1/chat/completions", "k", nil)
		if err != nil {
			t.Fatalf("buildUpstreamRequest(%q): %v", ua, err)
		}
		if got := out.Header.Get("User-Agent"); got != ua {
			t.Fatalf("User-Agent for %q = %q, want %q", ua, got, ua)
		}
	}
}

func TestCloudflare1010NotCredentialFailure(t *testing.T) {
	fr := &forwardResult{
		status: 403,
		body:   []byte(`{"title":"Error 1010: Access denied","status":403,"error_code":1010,"error_name":"browser_signature_banned","cloudflare_error":true}`),
	}
	if !isCloudflareUserAgentBlock(fr) {
		t.Fatal("expected Cloudflare 1010 response to be detected as WAF user-agent block")
	}
	if credentialFailure(fr) {
		t.Fatal("Cloudflare 1010 WAF block must not be classified as a credential failure")
	}
	if got := upstreamFailureReason(fr); got != "waf user-agent blocked" {
		t.Fatalf("upstreamFailureReason = %q, want %q", got, "waf user-agent blocked")
	}
}

func TestStreamTerminalReportRecognizesDoneMarker(t *testing.T) {
	sse := []byte("data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	if !streamTerminalReportOf(sse).complete {
		t.Fatal("expected SSE payload ending with data: [DONE] to be marked complete")
	}
	incomplete := []byte("data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
	if streamTerminalReportOf(incomplete).complete {
		t.Fatal("expected truncated SSE payload without terminator to be incomplete")
	}
}
