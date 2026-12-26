package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aisense/internal/config"
)

func TestKnownFirstCachedHistoryStreamsBeyondCatalogBudget(t *testing.T) {
	for _, requested := range []string{"mimo-v2-flash", "auto-best", "auto-cheap"} {
		t.Run(requested, func(t *testing.T) {
			var calls, unknownCalls atomic.Int32
			working := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				io.Copy(io.Discard, r.Body)
				select {
				case <-time.After(2200 * time.Millisecond):
				case <-r.Context().Done():
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"OK\"}}]}\n\n")
				w.(http.Flusher).Flush()
				select {
				case <-time.After(2200 * time.Millisecond):
				case <-r.Context().Done():
					return
				}
				io.WriteString(w, "data: [DONE]\n\n")
			}))
			defer working.Close()
			unknown := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				unknownCalls.Add(1)
				io.WriteString(w, okCompletion)
			}))
			defer unknown.Close()
			model := "mimo-v2-flash"
			up := &config.Upstream{ID: "cached", Enabled: true, AuthMode: "none", BaseURL: working.URL, Models: []string{model}}
			p := protocolGateway(t, up, &config.Upstream{ID: "unknown", Enabled: true, AuthMode: "none", BaseURL: unknown.URL, Models: []string{model}})
			useMeasuredRouting(t, p)
			if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.ResponseStartTimeoutSeconds = 1; return nil }); err != nil {
				t.Fatal(err)
			}
			// No current timing sample: persisted success alone must survive a restart.
			p.setCachedUpstream("openai", model, up, "")
			reloaded, err := config.Load(p.Cfg.Path())
			if err != nil {
				t.Fatal(err)
			}
			fresh := New(reloaded, p.Store)
			t.Cleanup(fresh.CloseTestConnections)
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			body := `{"model":"` + requested + `","stream":true,"messages":[{"role":"user","content":"` + strings.Repeat("x", 65<<10) + `"}]}`
			r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)).WithContext(ctx)
			r.Header.Set("Authorization", "Bearer client-key")
			w := httptest.NewRecorder()
			fresh.ServeOpenAI(w, r)
			if w.Code != 200 || !strings.Contains(w.Body.String(), "[DONE]") || calls.Load() != 1 || unknownCalls.Load() != 0 {
				t.Fatalf("cached history was cut off or fell back: status=%d cached=%d unknown=%d", w.Code, calls.Load(), unknownCalls.Load())
			}
		})
	}
}

func TestKnownFirstStalledCachedProviderLeavesNextProviderItsBudget(t *testing.T) {
	var stalledCalls, goodCalls atomic.Int32
	stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stalledCalls.Add(1)
		io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer stalled.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		goodCalls.Add(1)
		io.WriteString(w, okCompletion)
	}))
	defer good.Close()
	model := "mimo-v2-flash"
	badUp := &config.Upstream{ID: "stalled", Enabled: true, Priority: 0, AuthMode: "none", BaseURL: stalled.URL, Models: []string{model}}
	goodUp := &config.Upstream{ID: "working", Enabled: true, Priority: 10, AuthMode: "none", BaseURL: good.URL, Models: []string{model}}
	p := protocolGateway(t, badUp, goodUp)
	useMeasuredRouting(t, p)
	if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.ResponseStartTimeoutSeconds = 1; return nil }); err != nil {
		t.Fatal(err)
	}
	p.setCachedUpstream("openai", model, badUp, "")
	p.setCachedUpstream("openai", model, goodUp, "")
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"auto-best","messages":[]}`)).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer client-key")
	w := httptest.NewRecorder()
	p.ServeOpenAI(w, r)
	if w.Code != 200 || stalledCalls.Load() != 1 || goodCalls.Load() != 1 {
		t.Fatalf("stalled cache starved the second cache: status=%d stalled=%d good=%d", w.Code, stalledCalls.Load(), goodCalls.Load())
	}
}

func TestNamedHistoryCacheProofRespectsProtocolIdentityWithoutExpiration(t *testing.T) {
	for _, typ := range []string{"openai", "anthropic"} {
		t.Run(typ, func(t *testing.T) {
			up := &config.Upstream{ID: "working", Enabled: true, BaseURL: "https://working.invalid", AuthMode: "none", Models: []string{"m"}}
			p := protocolGateway(t, up)
			useMeasuredRouting(t, p)
			p.setCachedUpstream(typ, "m", up, "")
			r := withStartRoute(httptest.NewRequest("POST", "/", nil), up, "m")
			r = r.WithContext(context.WithValue(r.Context(), requestTypeKey{}, typ))
			if got := p.adaptiveStartTimeout(r, 108<<10); got != 42*time.Second {
				t.Fatalf("persisted named history was not protected: %s", got)
			}
			other := r.WithContext(context.WithValue(r.Context(), requestTypeKey{}, "other"))
			if got := p.adaptiveStartTimeout(other, 108<<10); got != 21*time.Second {
				t.Fatalf("different protocol inherited cached proof: %s", got)
			}
			changed := *up
			changed.BaseURL = "https://replacement.invalid"
			if got := p.adaptiveStartTimeout(withStartRoute(r, &changed, "m"), 108<<10); got != 21*time.Second {
				t.Fatalf("edited endpoint inherited cached proof: %s", got)
			}
			if err := p.Cfg.Update(func(c *config.Config) error { c.CachedRoutes = nil; return nil }); err != nil {
				t.Fatal(err)
			}
			p.cachedUpstreamMu.Lock()
			p.cachedUpstreams[upstreamCacheKey(typ, "m")].CachedAt = time.Now().Add(-48 * time.Hour)
			p.cachedUpstreamMu.Unlock()
			if got := p.adaptiveStartTimeout(r, 108<<10); got != 42*time.Second {
				t.Fatalf("old verified route lost its proven startup allowance: %s", got)
			}
		})
	}
}
