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

func TestUnresponsiveEndpointIsNotRetriedForEveryFallbackModel(t *testing.T) {
	for _, failure := range []string{"no-output", "server-error"} {
		t.Run(failure, func(t *testing.T) {
			var calls atomic.Int32
			var recovered atomic.Bool
			bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				io.Copy(io.Discard, r.Body)
				if recovered.Load() {
					io.WriteString(w, openaiReply)
					return
				}
				if failure == "server-error" {
					w.WriteHeader(503)
					io.WriteString(w, `{"error":{"message":"server temporarily unavailable"}}`)
					return
				}
				<-r.Context().Done()
			}))
			defer bad.Close()
			good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, openaiReply) }))
			defer good.Close()
			up := &config.Upstream{ID: "unresponsive", Enabled: true, AuthMode: "none", BaseURL: bad.URL, Priority: -100, Models: []string{"glm-5.3-flash", "deepseek-v4-flash"}}
			p := protocolGateway(t, up, &config.Upstream{ID: "good", Enabled: true, AuthMode: "none", BaseURL: good.URL, Priority: 100, Models: []string{"deepseek-v4-flash"}})
			if err := p.Cfg.Update(func(c *config.Config) error {
				c.Models.AutomaticFallback = true
				c.Routing.ResponseStartTimeoutSeconds = 1
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.3-flash","messages":[]}`)).WithContext(ctx)
			r.Header.Set("Authorization", "Bearer client-key")
			w := httptest.NewRecorder()
			p.ServeOpenAI(w, r)
			if w.Code != 200 || calls.Load() != 1 {
				t.Fatalf("fallback retried an unresponsive endpoint under another model: status=%d calls=%d", w.Code, calls.Load())
			}
			if failure == "no-output" && p.Health.FailureRank(up, "deepseek-v4-flash") != 0 {
				t.Fatal("request-local suppression changed another model's persistent health")
			}
			recovered.Store(true)
			nextRequest := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.3-flash","messages":[]}`))
			nextRequest.Header.Set("Authorization", "Bearer client-key")
			nextRequest.Header.Set("X-Aisense-Routing", "exact")
			next := httptest.NewRecorder()
			p.ServeOpenAI(next, nextRequest)
			if next.Code != 200 || calls.Load() != 2 {
				t.Fatalf("a later request inherited the previous request's suppression: status=%d calls=%d", next.Code, calls.Load())
			}
		})
	}
}

func TestModelSpecificRefusalStillAllowsOtherModelsOnSameEndpoint(t *testing.T) {
	for _, status := range []int{404, 500} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var alternate atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct{ Model string }
				json.NewDecoder(r.Body).Decode(&body)
				if strings.Contains(body.Model, "glm") {
					w.WriteHeader(status)
					if status == 404 {
						io.WriteString(w, `{"error":{"message":"model not found"}}`)
					} else {
						io.WriteString(w, `{"error":{"type":"invalid_request_error","param":"max_tokens","message":"Unknown parameter: max_tokens"}}`)
					}
					return
				}
				alternate.Add(1)
				io.WriteString(w, openaiReply)
			}))
			defer api.Close()
			p := protocolGateway(t, &config.Upstream{ID: "working", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: []string{"glm-5.3-flash", "deepseek-v4-flash"}})
			if err := p.Cfg.Update(func(c *config.Config) error { c.Models.AutomaticFallback = true; return nil }); err != nil {
				t.Fatal(err)
			}
			if w := protocolRequest(p, "openai", `{"model":"glm-5.3-flash","max_tokens":256,"messages":[]}`); w.Code != 200 || alternate.Load() != 1 {
				t.Fatalf("a model refusal suppressed a working endpoint: status=%d alternate=%d", w.Code, alternate.Load())
			}
		})
	}
}

func TestEndpointEditDoesNotInheritRequestSuppression(t *testing.T) {
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, openaiReply) }))
	defer good.Close()
	var p *Proxy
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := p.Cfg.Update(func(c *config.Config) error { c.Upstreams[0].BaseURL = good.URL; return nil }); err != nil {
			t.Error(err)
		}
		w.WriteHeader(503)
		io.WriteString(w, `{"error":{"message":"server unavailable"}}`)
	}))
	defer bad.Close()
	p = protocolGateway(t, &config.Upstream{ID: "edited", Enabled: true, AuthMode: "none", BaseURL: bad.URL, Models: []string{"glm-5.3-flash", "deepseek-v4-flash"}})
	if err := p.Cfg.Update(func(c *config.Config) error { c.Models.AutomaticFallback = true; return nil }); err != nil {
		t.Fatal(err)
	}
	if w := protocolRequest(p, "openai", `{"model":"glm-5.3-flash","messages":[]}`); w.Code != 200 {
		t.Fatalf("edited endpoint inherited old failure: %d %s", w.Code, w.Body.String())
	}
}
