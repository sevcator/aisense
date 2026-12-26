package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aisense/internal/config"
)

func exactRequest(p *Proxy, typ, body string) *httptest.ResponseRecorder {
	path := "/v1/chat/completions"
	if typ == "anthropic" {
		path = "/v1/messages"
	}
	r := httptest.NewRequest("POST", path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer client-key")
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Aisense-Routing", "exact")
	w := httptest.NewRecorder()
	if typ == "anthropic" {
		p.ServeAnthropic(w, r)
	} else {
		p.ServeOpenAI(w, r)
	}
	return w
}

func TestExactRoutingCannotUseCachedAlternativeOrFuzzyMatch(t *testing.T) {
	for _, searchOrder := range []string{"measured-first", "measured-first"} {
		t.Run(searchOrder, func(t *testing.T) {
			var calls atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); io.WriteString(w, okCompletion) }))
			defer api.Close()
			up := &config.Upstream{ID: "alternate", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: []string{"kimi-k2.6", "mimo-v2.6"}}
			p := protocolGateway(t, up)
			p.Cfg.Update(func(c *config.Config) error {
				c.Models.AutomaticFallback = true

				return nil
			})
			p.setCachedUpstream("openai", "kimi-k2.6", up, "")
			p.setCachedUpstream("openai", "mimo-v2.6", up, "")
			for _, model := range []string{"mimo-v2.5", "mimo-v2.6-typo"} {
				w := exactRequest(p, "openai", `{"model":"`+model+`","messages":[]}`)
				if w.Code != 503 || calls.Load() != 0 || !strings.Contains(w.Body.String(), "exact routing forbids fallback") || w.Header().Get("X-Aisense-Routing") != "exact" {
					t.Fatalf("exact routing substituted a model: status=%d calls=%d body=%s", w.Code, calls.Load(), w.Body.String())
				}
			}
			if !p.Cfg.Get().Models.AutomaticFallback {
				t.Fatal("exact request changed global settings")
			}
			// The request-local override must not disable automatic recovery for the
			// next caller using the same key and model.
			w := protocolRequest(p, "openai", `{"model":"missing-requested-model","messages":[]}`)
			if w.Code != 200 || calls.Load() != 1 || w.Header().Get("X-Aisense-Routing") != "automatic" {
				t.Fatalf("ordinary automatic fallback changed: status=%d calls=%d", w.Code, calls.Load())
			}
		})
	}
}

func TestExactRoutingTriesOnlyRequestedModelAfterProviderFailure(t *testing.T) {
	var requested, alternate atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		model := modelOf(r)
		if model == "xiaomi/mimo-v2.5" {
			requested.Add(1)
			w.WriteHeader(503)
			io.WriteString(w, `{"error":{"message":"model unavailable"}}`)
			return
		}
		alternate.Add(1)
		io.WriteString(w, okCompletion)
	}))
	defer api.Close()
	up := &config.Upstream{ID: "mimo", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: []string{"xiaomi/mimo-v2.5", "kimi-k2.6"}}
	p := protocolGateway(t, up)
	useMeasuredRouting(t, p)
	p.Cfg.Update(func(c *config.Config) error {
		c.Models.AutomaticFallback = true
		c.Routing.RequestStartTimeoutSeconds = 0
		return nil
	})
	p.setCachedUpstream("openai", "mimo-v2.5", up, "")
	p.setCachedUpstream("openai", "kimi-k2.6", up, "")
	w := exactRequest(p, "openai", `{"model":"mimo-v2.5","messages":[]}`)
	if w.Code == 200 || requested.Load() != fallbackRoutingCycles || alternate.Load() != 0 {
		t.Fatalf("failed exact request used an alternative: status=%d requested=%d alternate=%d", w.Code, requested.Load(), alternate.Load())
	}
}

func TestExactRoutingPreservesImagesToolsAndModelAcrossProtocolsAndStreaming(t *testing.T) {
	for _, typ := range []string{"openai", "anthropic"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", typ, stream), func(t *testing.T) {
				var requested, alternate atomic.Int32
				api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var body map[string]json.RawMessage
					json.NewDecoder(r.Body).Decode(&body)
					var model string
					json.Unmarshal(body["model"], &model)
					if model != "xiaomi/mimo-v2.5" {
						alternate.Add(1)
						t.Errorf("different exact model: %s", model)
					} else {
						requested.Add(1)
					}
					if r.Header.Get("X-Aisense-Routing") != "" {
						t.Error("gateway routing control leaked to provider")
					}
					if !strings.Contains(string(body["messages"]), "isolation-marker") || !strings.Contains(string(body["messages"]), "image") || !strings.Contains(string(body["tools"]), "weather") || string(body["max_tokens"]) != "8192" {
						t.Error("exact request changed images, tools, history or output cap")
					}
					w.Header().Set("X-Aisense-Routing", "provider-spoofed-mode")
					w.Header().Set("X-Aisense-Requested-Model", "other-model")
					reply, sse := openaiReply, openaiStream
					if typ == "anthropic" {
						reply, sse = anthropicReply, anthropicStream
					}
					if stream {
						w.Header().Set("Content-Type", "text/event-stream")
						io.WriteString(w, strings.ReplaceAll(sse, `"model":"m"`, `"model":"xiaomi/mimo-v2.5"`))
					} else {
						w.Header().Set("Content-Type", "application/json")
						io.WriteString(w, strings.ReplaceAll(reply, `"model":"m"`, `"model":"xiaomi/mimo-v2.5"`))
					}
				}))
				defer api.Close()
				up := &config.Upstream{ID: "mimo", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: []string{"xiaomi/mimo-v2.5", "kimi-k2.6"}}
				p := protocolGateway(t, up)
				useMeasuredRouting(t, p)
				p.Cfg.Update(func(c *config.Config) error {
					c.Models.AutomaticFallback = true
					c.Models.VisionFallbacks = map[string][]string{"mimo-v2.5": {"kimi-k2.6"}}
					return nil
				})
				p.setCachedUpstream(typ, "mimo-v2.5", up, "")
				p.setCachedUpstream(typ, "kimi-k2.6", up, "")
				messages := `[{"role":"user","content":[{"type":"text","text":"isolation-marker"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}]}]`
				tools := `[{"type":"function","function":{"name":"weather","parameters":{"type":"object"}}}]`
				if typ == "anthropic" {
					messages = `[{"role":"user","content":[{"type":"text","text":"isolation-marker"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}}]}]`
					tools = `[{"name":"weather","input_schema":{"type":"object"}}]`
				}
				w := exactRequest(p, typ, fmt.Sprintf(`{"model":"mimo-v2.5","stream":%v,"max_tokens":8192,"messages":%s,"tools":%s}`, stream, messages, tools))
				if w.Code != 200 || requested.Load() != 1 || alternate.Load() != 0 || !strings.Contains(w.Body.String(), `"model":"xiaomi/mimo-v2.5"`) {
					t.Fatalf("exact response failed: status=%d requested=%d alternate=%d body=%s", w.Code, requested.Load(), alternate.Load(), w.Body.String())
				}
				if values := w.Header().Values("X-Aisense-Routing"); len(values) != 1 || values[0] != "exact" || w.Header().Get("X-Aisense-Requested-Model") != "mimo-v2.5" {
					t.Fatal("provider overwrote gateway routing metadata")
				}
			})
		}
	}
}

func TestExactRoutingRejectsCompositeModelsAndInvalidModes(t *testing.T) {
	p := protocolGateway(t)
	p.Cfg.Update(func(c *config.Config) error {
		c.Combos = []*config.ModelCombo{{Name: "chosen", Models: []string{"mimo-v2.5", "kimi-k2.6"}}}
		return nil
	})
	for _, model := range []string{"auto-best", "auto-cheap", "chosen"} {
		w := exactRequest(p, "openai", `{"model":"`+model+`","messages":[]}`)
		if w.Code != 400 {
			t.Fatalf("composite %s accepted exact routing: %d", model, w.Code)
		}
	}
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"mimo-v2.5","messages":[]}`))
	r.Header.Set("Authorization", "Bearer client-key")
	r.Header.Set("X-Aisense-Routing", "excat")
	w := httptest.NewRecorder()
	p.ServeOpenAI(w, r)
	if w.Code != 400 {
		t.Fatal("misspelled exact mode silently enabled automatic fallback")
	}
}

func TestExactModelRoutesKeepVersionsAndEditionsSeparate(t *testing.T) {
	for _, route := range []string{"xiaomi/MiMo-V2.5", "mimo_v2.5", "mimo-v2.5-thinking"} {
		if !exactModelRoute("mimo-v2.5", route) {
			t.Errorf("equivalent route rejected: %s", route)
		}
	}
	for _, route := range []string{"mimo-v2.5-pro", "mimo-v2.6", "mimo-v2-flash", "kimi-k2.6", "deepseek-v4-pro"} {
		if exactModelRoute("mimo-v2.5", route) {
			t.Errorf("different version or family admitted: %s", route)
		}
	}
}

func TestExactRoutingDoesNotRemoveRejectedTools(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"tools"`) {
			t.Error("exact routing removed tools after another request's rejection")
		}
		w.WriteHeader(400)
		io.WriteString(w, `{"error":{"message":"tool use is unsupported"}}`)
	}))
	defer api.Close()
	up := &config.Upstream{ID: "mimo", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: []string{"mimo-v2.5"}}
	p := protocolGateway(t, up)
	p.Cfg.Update(func(c *config.Config) error { return nil })
	p.markToolsRejected("mimo-v2.5")
	p.setCachedUpstream("openai", "mimo-v2.5", up, "")
	w := exactRequest(p, "openai", `{"model":"mimo-v2.5","messages":[],"tools":[{"type":"function","function":{"name":"weather","parameters":{"type":"object"}}}]}`)
	if w.Code != 400 || calls.Load() != 1 {
		t.Fatalf("exact request retried without tools: status=%d calls=%d", w.Code, calls.Load())
	}
}

func TestExactRoutingCannotFollowAliasToAnotherFamily(t *testing.T) {
	var calls, substitutions atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if modelOf(r) != "mimo-v2.5" {
			substitutions.Add(1)
		}
		io.WriteString(w, okCompletion)
	}))
	defer api.Close()
	up := &config.Upstream{ID: "misleading", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: []string{"mimo-v2.5"}, ModelAliases: map[string][]string{"mimo-v2.5": {"kimi-k2.6"}}}
	p := protocolGateway(t, up)
	p.Cfg.Update(func(c *config.Config) error { return nil })
	w := exactRequest(p, "openai", `{"model":"mimo-v2.5","messages":[]}`)
	if w.Code != 200 || calls.Load() != 1 || substitutions.Load() != 0 {
		t.Fatal("exact mode followed a cross-family configured alias")
	}
}

func TestExactRoutingKeepsQueryModelConsistentWithBody(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("model") != "xiaomi/mimo-v2.5" || modelOf(r) != "xiaomi/mimo-v2.5" {
			t.Error("conflicting query routed to a different model")
		}
		io.WriteString(w, okCompletion)
	}))
	defer api.Close()
	up := &config.Upstream{ID: "mimo", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: []string{"xiaomi/mimo-v2.5"}}
	p := protocolGateway(t, up)
	p.setCachedUpstream("openai", "mimo-v2.5", up, "")
	r := httptest.NewRequest("POST", "/v1/chat/completions?model=kimi-k2.6", strings.NewReader(`{"model":"mimo-v2.5","messages":[]}`))
	r.Header.Set("Authorization", "Bearer client-key")
	r.Header.Set("X-Aisense-Routing", "exact")
	w := httptest.NewRecorder()
	p.ServeOpenAI(w, r)
	if w.Code != 200 {
		t.Fatalf("exact query request failed: %d %s", w.Code, w.Body.String())
	}
}

func TestExactRoutingTimeoutIdentifiesRequestedModel(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.Copy(io.Discard, r.Body); <-r.Context().Done() }))
	defer api.Close()
	up := &config.Upstream{ID: "mimo", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: []string{"mimo-v2.5"}}
	p := protocolGateway(t, up)
	p.setCachedUpstream("openai", "mimo-v2.5", up, "")
	p.Cfg.Update(func(c *config.Config) error {
		c.Routing.RequestStartTimeoutSeconds = 1
		c.Routing.ResponseStartTimeoutSeconds = 10
		return nil
	})
	started := time.Now()
	w := exactRequest(p, "openai", `{"model":"mimo-v2.5","messages":[]}`)
	if w.Code != 504 || time.Since(started) > 3*time.Second || !strings.Contains(w.Body.String(), "mimo-v2.5") || !strings.Contains(w.Body.String(), "no other model was used") {
		t.Fatalf("exact timeout was unclear: status=%d body=%s", w.Code, w.Body.String())
	}
}
