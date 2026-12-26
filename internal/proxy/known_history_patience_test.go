package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aisense/internal/config"
)

func TestUnknownFirstWorkingHistoryPatienceIsBoundedAndEvidenceScoped(t *testing.T) {
	up := &config.Upstream{ID: "working", Enabled: true, BaseURL: "https://working.invalid", AuthMode: "none", Models: []string{"m"}}
	p := protocolGateway(t, up)
	useMeasuredRouting(t, p)
	r := withStartRoute(httptest.NewRequest("POST", "/v1/chat/completions", nil), up, "m")
	if got := p.adaptiveStartTimeout(r, 108<<10); got != 21*time.Second {
		t.Fatalf("untested history budget grew: %s", got)
	}
	p.Health.RecordLatency(up, "m", 13*time.Second)
	if got := p.adaptiveStartTimeout(r, 108<<10); got != 42*time.Second {
		t.Fatalf("proven large-history prefill was not protected: %s", got)
	}
	if got := p.adaptiveStartTimeout(r, 100); got != 20500*time.Millisecond {
		t.Fatalf("small request lost its observed startup margin: %s", got)
	}
	if got := p.adaptiveStartTimeout(r, 10<<20); got != 120*time.Second {
		t.Fatalf("working history allowance is unbounded: %s", got)
	}
	other := withStartRoute(r, up, "other")
	if got := p.adaptiveStartTimeout(other, 108<<10); got != 21*time.Second {
		t.Fatalf("different model inherited working evidence: %s", got)
	}
	useMeasuredRouting(t, p)
	if got := p.adaptiveStartTimeout(r, 108<<10); got != 42*time.Second {
		t.Fatalf("cached-first search lost proven history patience: %s", got)
	}
}

func TestUnknownFirstLargeProvenHistoryCanReachToolOutput(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		select {
		case <-time.After(3200 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call\",\"type\":\"function\",\"function\":{\"name\":\"probe\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer api.Close()
	up := &config.Upstream{ID: "working", Enabled: true, BaseURL: api.URL, AuthMode: "none", Models: []string{"m"}}
	p := protocolGateway(t, up)
	useMeasuredRouting(t, p)
	// Leave scheduling headroom under the full Windows suite: this response
	// still exceeds the unproven 3s budget, but fits the proven 6s allowance.
	if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.ResponseStartTimeoutSeconds = 2; return nil }); err != nil {
		t.Fatal(err)
	}
	p.Health.RecordLatency(up, "m", 500*time.Millisecond)
	p.setCachedUpstream("openai", "m", up, "")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	body := `{"model":"m","stream":true,"tools":[{"type":"function","function":{"name":"probe","parameters":{"type":"object"}}}],"messages":[{"role":"user","content":"` + strings.Repeat("x", 65<<10) + `"}]}`
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer client-key")
	w := httptest.NewRecorder()
	p.ServeOpenAI(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "tool_calls") || !strings.Contains(w.Body.String(), "[DONE]") {
		t.Fatalf("proven agent history still lost to the small-request deadline: status=%d", w.Code)
	}
}
