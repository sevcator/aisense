package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aisense/internal/config"
)

func TestGLMObservedSlowStartGetsEnoughTimeAfterRestart(t *testing.T) {
	up := &config.Upstream{ID: "glm", BaseURL: "https://glm.invalid/v1", Enabled: true, AuthMode: "none", Models: []string{"glm-5.3-flash", "other"}}
	p := protocolGateway(t, up)
	for _, d := range []time.Duration{20570 * time.Millisecond, 20392 * time.Millisecond} {
		p.Health.RecordLatency(up, "glm-5.3-flash", d)
	}
	p.setCachedUpstream("openai", "glm-5.3-flash", up, "")
	reloaded, err := config.Load(p.Cfg.Path())
	if err != nil {
		t.Fatal(err)
	}
	fresh := New(reloaded, p.Store)
	t.Cleanup(fresh.CloseTestConnections)
	r := withStartRoute(httptest.NewRequest("POST", "/v1/chat/completions", nil), reloaded.Get().Upstreams[0], "glm-5.3-flash")
	if got := fresh.adaptiveStartTimeout(r, 512); got < 31*time.Second || got > 120*time.Second {
		t.Fatalf("observed valid GLM start is killed by its startup budget: %s", got)
	}
	if got := fresh.adaptiveStartTimeout(withStartRoute(r, up, "other"), 512); got != 20*time.Second {
		t.Fatalf("GLM observation widened another model's budget: %s", got)
	}
	if got := fresh.adaptiveStartTimeout(withStartRoute(r, up, "z-ai/glm-5.3-flash"), 512); got != 20*time.Second {
		t.Fatalf("GLM observation widened another raw model's budget: %s", got)
	}
}

func TestGLMFastPrefixedRouteAndCredentialWinAfterRestart(t *testing.T) {
	const model, raw = "glm-5.3-flash", "z-ai/glm-5.3-flash"
	var good, wrong atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Model string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Model != raw || r.Header.Get("Authorization") != "Bearer working" {
			wrong.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":{"message":"unexpected raw model or credential"}}`)
			return
		}
		good.Add(1)
		io.WriteString(w, okCompletion)
	}))
	defer api.Close()
	calls := &routingCalls{}
	slow := calls.upstream(t, "slow", []string{model}, http.StatusOK)
	slow.Priority = -100
	fast := &config.Upstream{ID: "fast", Enabled: true, Type: "openai", AuthMode: "swap", BaseURL: api.URL,
		Models: []string{model}, ModelAliases: map[string][]string{model: {raw}},
		APIKeys: []string{"empty-account", "working", "another-empty-account"}, Priority: 100}
	p := protocolGateway(t, slow, fast)
	p.Health.RecordLatency(slow, model, 20570*time.Millisecond)
	p.Health.RecordLatency(fast, raw, 1400*time.Millisecond)
	p.setCachedUpstream("openai", model, fast, "working", raw)
	p.setCachedUpstream("openai", model, slow, "", model) // latest winner is deliberately slower
	reloaded, err := config.Load(p.Cfg.Path())
	if err != nil {
		t.Fatal(err)
	}
	fresh := New(reloaded, p.Store)
	t.Cleanup(fresh.CloseTestConnections)
	for i := 0; i < 3; i++ {
		if w := protocolRequest(fresh, "openai", `{"model":"glm-5.3-flash","messages":[]}`); w.Code != http.StatusOK {
			t.Fatalf("GLM cached route failed: %d %s", w.Code, w.Body.String())
		}
	}
	if good.Load() != 3 || wrong.Load() != 0 || len(calls.snapshot()) != 0 {
		t.Fatalf("GLM did not reuse its fastest exact route and credential: good=%d wrong=%d slow=%v", good.Load(), wrong.Load(), calls.snapshot())
	}
}

func TestCredentialCooldownDuringSearchDoesNotPenalizeProvider(t *testing.T) {
	var p *Proxy
	var skippedCalls atomic.Int32
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.markUpstreamKeyFailure(p.Cfg.Get().Upstreams[1], "cooling", http.StatusUnauthorized, nil)
		w.WriteHeader(http.StatusServiceUnavailable)
		io.WriteString(w, `{"error":{"message":"temporarily unavailable"}}`)
	}))
	defer first.Close()
	skipped := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		skippedCalls.Add(1)
		io.WriteString(w, okCompletion)
	}))
	defer skipped.Close()
	last := (&routingCalls{}).upstream(t, "last", []string{"glm-5.3-flash"}, http.StatusOK)
	last.Priority = 2
	up := &config.Upstream{ID: "cooling", Enabled: true, Type: "openai", AuthMode: "swap", BaseURL: skipped.URL,
		Models: []string{"glm-5.3-flash"}, APIKeys: []string{"cooling"}, Priority: 1}
	p = protocolGateway(t, &config.Upstream{ID: "first", Enabled: true, Type: "openai", AuthMode: "none", BaseURL: first.URL, Models: []string{"glm-5.3-flash"}}, up, last)
	if w := protocolRequest(p, "openai", `{"model":"glm-5.3-flash","messages":[]}`); w.Code != http.StatusOK {
		t.Fatalf("search did not reach the next ready GLM provider: %d %s", w.Code, w.Body.String())
	}
	if skippedCalls.Load() != 0 || p.Health.FailureRank(up, "glm-5.3-flash") != 0 {
		t.Fatalf("local credential cooldown damaged provider health: calls=%d rank=%d", skippedCalls.Load(), p.Health.FailureRank(up, "glm-5.3-flash"))
	}
}

func TestLearnedGLMStartCanReachThinkingBeforeBudgetAndFinishStreaming(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(1150 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"thinking\"}}]}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
			return
		}
		io.WriteString(w, openaiStream)
	}))
	defer api.Close()
	up := &config.Upstream{ID: "glm", BaseURL: api.URL, Enabled: true, AuthMode: "none", Models: []string{"glm-5.3-flash"}}
	p := protocolGateway(t, up)
	if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.ResponseStartTimeoutSeconds = 1; return nil }); err != nil {
		t.Fatal(err)
	}
	p.Health.RecordLatency(up, "glm-5.3-flash", 1150*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.3-flash","stream":true,"messages":[]}`)).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer client-key")
	r.Header.Set("X-Aisense-Routing", "exact")
	w := httptest.NewRecorder()
	p.ServeOpenAI(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "[DONE]") {
		t.Fatalf("known working GLM still times out or cuts its active stream: %d %s", w.Code, w.Body.String())
	}
}
