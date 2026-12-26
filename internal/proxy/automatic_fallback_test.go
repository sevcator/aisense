package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"aisense/internal/config"
)

func TestAutomaticFallbackKeepsAgentRequestAndReportsAnsweringModel(t *testing.T) {
	var preferred, alternate atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var doc map[string]json.RawMessage
		json.NewDecoder(r.Body).Decode(&doc)
		var model string
		json.Unmarshal(doc["model"], &model)
		if strings.Contains(strings.ToLower(model), "deepseek") {
			preferred.Add(1)
			w.WriteHeader(402)
			io.WriteString(w, `{"error":{"message":"Prompt tokens limit exceeded: 82097 > 33724"}}`)
			return
		}
		alternate.Add(1)
		if model != "gpt-5.5" || string(doc["max_completion_tokens"]) != "8192" || !strings.Contains(string(doc["tools"]), "weather") || !strings.Contains(string(doc["messages"]), "9007199254740993") || string(doc["reasoning_effort"]) != `"medium"` {
			t.Error("fallback altered the limit, tools, history, effort or integer precision")
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, strings.ReplaceAll(openaiReply, `"model":"m"`, `"model":"gpt-5.5"`))
	}))
	defer api.Close()
	up := &config.Upstream{ID: "api", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: []string{"deepseek-v4-flash"}}
	alt := &config.Upstream{ID: "alternate", Enabled: true, AuthMode: "none", BaseURL: api.URL + "/alternate", Models: []string{"gpt-5.5"}}
	p := protocolGateway(t, up, alt)
	useMeasuredRouting(t, p)
	p.Cfg.Update(func(c *config.Config) error { c.Models.AutomaticFallback = true; return nil })
	p.setCachedUpstream("openai", "deepseek-v4-flash", up, "")
	p.setCachedUpstream("openai", "gpt-5.5", alt, "")
	w := protocolRequest(p, "openai", `{"model":"deepseek-v4-flash","max_completion_tokens":8192,"reasoning_effort":"medium","messages":[{"role":"user","content":"task","task_id":9007199254740993}],"tools":[{"type":"function","function":{"name":"weather","parameters":{"type":"object"}}}]}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"model":"gpt-5.5"`) || !strings.Contains(w.Body.String(), `"tool_calls"`) || preferred.Load() == 0 || alternate.Load() != 1 {
		t.Fatalf("automatic recovery failed: status=%d preferred=%d alternate=%d body=%s", w.Code, preferred.Load(), alternate.Load(), w.Body.String())
	}
	if w.Header().Get("X-Aisense-Routing") != "automatic" || w.Header().Get("X-Aisense-Requested-Model") != "deepseek-v4-flash" {
		t.Fatal("automatic routing was not disclosed")
	}
}

func TestAutomaticFallbackUsesCachedAlternativeBeforeUnknownNamedProviders(t *testing.T) {
	var named atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(strings.ToLower(modelOf(r)), "deepseek") {
			named.Add(1)
			w.WriteHeader(503)
			return
		}
		io.WriteString(w, okCompletion)
	}))
	defer api.Close()
	up := &config.Upstream{ID: "api", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: []string{"deepseek-v4-flash", "glm-5.1"}}
	p := protocolGateway(t, up)
	useMeasuredRouting(t, p)
	p.Cfg.Update(func(c *config.Config) error { c.Models.AutomaticFallback = true; return nil })
	p.setCachedUpstream("openai", "glm-5.1", up, "")
	w := protocolRequest(p, "openai", `{"model":"deepseek-v4-flash","messages":[]}`)
	if w.Code != 200 || named.Load() != 0 {
		t.Fatalf("speculative named route consumed the fallback's turn: status=%d named=%d", w.Code, named.Load())
	}
}

func TestAutomaticFallbackFromSmallGemma(t *testing.T) {
	for _, mode := range []string{"working", "failed", "uncached", "measured-first"} {
		t.Run(mode, func(t *testing.T) {
			var preferred, alternate atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var doc map[string]json.RawMessage
				json.NewDecoder(r.Body).Decode(&doc)
				var model string
				json.Unmarshal(doc["model"], &model)
				if !strings.Contains(string(doc["tools"]), "weather") || !strings.Contains(string(doc["messages"]), "task") || string(doc["max_tokens"]) != "8192" {
					t.Error("automatic routing changed tools, history or explicit cap")
				}
				if strings.Contains(model, "gemma") {
					preferred.Add(1)
					if mode != "working" {
						w.WriteHeader(503)
						io.WriteString(w, `{"error":{"message":"Model is unavailable"}}`)
						return
					}
				} else {
					alternate.Add(1)
				}
				io.WriteString(w, strings.ReplaceAll(openaiReply, `"model":"m"`, `"model":"`+model+`"`))
			}))
			defer api.Close()
			up := &config.Upstream{ID: "preferred", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: []string{"google/gemma-4-12b-it"}}
			alt := &config.Upstream{ID: "alternate", Enabled: true, AuthMode: "none", BaseURL: api.URL + "/alt", Models: []string{"glm-5.1"}}
			p := protocolGateway(t, up, alt)
			useMeasuredRouting(t, p)
			p.Cfg.Update(func(c *config.Config) error {
				c.Models.AutomaticFallback = true
				if mode == "measured-first" {

				}
				return nil
			})
			if eligible, _ := p.Cfg.Get().Models.AgentTierDecision("gemma-4-12b-it"); eligible {
				t.Fatal("test requires Gemma outside the agent tier pool")
			}
			if mode != "uncached" {
				p.setCachedUpstream("openai", "gemma-4-12b-it", up, "")
			}
			p.setCachedUpstream("openai", "glm-5.1", alt, "")
			w := protocolRequest(p, "openai", `{"model":"gemma-4-12b-it","max_tokens":8192,"messages":[{"role":"user","content":"task"}],"tools":[{"type":"function","function":{"name":"weather","parameters":{"type":"object"}}}]}`)
			wantPreferred, wantAlternate := int32(1), int32(1)
			answerModel := "glm-5.1"
			if mode == "working" {
				wantAlternate, answerModel = 0, "google/gemma-4-12b-it"
			} else if mode == "uncached" {
				wantPreferred = 0
			}
			if w.Code != 200 || preferred.Load() != wantPreferred || alternate.Load() != wantAlternate || !strings.Contains(w.Body.String(), `"model":"`+answerModel+`"`) {
				t.Fatalf("Gemma recovery: status=%d preferred=%d alternate=%d body=%s", w.Code, preferred.Load(), alternate.Load(), w.Body.String())
			}
			if w.Header().Get("X-Aisense-Requested-Model") != "gemma-4-12b-it" {
				t.Fatal("requested preference not disclosed")
			}
			// The explicit preference must not promote Gemma into other requests.
			for _, model := range p.automaticModelWalk("deepseek-v4-flash", p.Cfg.Get().APIKeys[0]) {
				if strings.Contains(model, "gemma") {
					t.Fatal("explicit preference escaped into the alternative pool")
				}
			}
		})
	}
}

func TestAutomaticFallbackIsOptInAndCannotBroadenClientPermissions(t *testing.T) {
	for _, mode := range []string{"disabled", "restricted", "combo", "non-chat", "working"} {
		t.Run(mode, func(t *testing.T) {
			var other atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				model := modelOf(r)
				if strings.Contains(strings.ToLower(model), "gpt") {
					other.Add(1)
				}
				if mode == "working" {
					io.WriteString(w, okCompletion)
					return
				}
				w.WriteHeader(402)
				io.WriteString(w, `{"error":{"message":"Insufficient credits"}}`)
			}))
			defer api.Close()
			model := "deepseek-v4-flash"
			if mode == "non-chat" {
				model = "text-embedding-3-small"
			}
			up := &config.Upstream{ID: "api", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: []string{model, "gpt-5.5"}}
			p := protocolGateway(t, up)
			useMeasuredRouting(t, p)
			p.Cfg.Update(func(c *config.Config) error {
				c.Models.AutomaticFallback = mode != "disabled"
				if mode == "restricted" {
					c.APIKeys[0].AllowedModels = []string{model}
				}
				if mode == "combo" {
					c.Combos = []*config.ModelCombo{{Name: "chosen", Models: []string{model}}}
				}
				return nil
			})
			p.setCachedUpstream("openai", model, up, "")
			p.setCachedUpstream("openai", "gpt-5.5", up, "")
			if mode == "combo" {
				model = "chosen"
			}
			w := protocolRequest(p, "openai", `{"model":"`+model+`","messages":[]}`)
			if other.Load() != 0 || mode == "working" && w.Code != 200 {
				t.Fatalf("unexpected model substitution in %s: status=%d other=%d", mode, w.Code, other.Load())
			}
		})
	}
}

func TestAutomaticFallbackStreamsAnthropicToolsAndReportsModel(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var doc map[string]json.RawMessage
		json.NewDecoder(r.Body).Decode(&doc)
		if string(doc["max_tokens"]) != "8192" || !strings.Contains(string(doc["tools"]), "weather") || !strings.Contains(string(doc["messages"]), "task") {
			t.Error("Anthropic fallback changed tools, history or explicit output cap")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, strings.ReplaceAll(anthropicStream, `"model":"m"`, `"model":"glm-5.1"`))
	}))
	defer api.Close()
	up := &config.Upstream{ID: "api", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: []string{"glm-5.1"}}
	p := protocolGateway(t, up)
	useMeasuredRouting(t, p)
	p.Cfg.Update(func(c *config.Config) error { c.Models.AutomaticFallback = true; return nil })
	p.setCachedUpstream("anthropic", "glm-5.1", up, "")
	w := protocolRequest(p, "anthropic", `{"model":"deepseek-v4-flash","stream":true,"max_tokens":8192,"messages":[{"role":"user","content":"task"}],"tools":[{"name":"weather","input_schema":{"type":"object"}}]}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"model":"glm-5.1"`) || !strings.Contains(w.Body.String(), "message_stop") {
		t.Fatalf("Anthropic automatic stream failed: status=%d body=%s", w.Code, w.Body.String())
	}
	// Other operations must retain exact-model routing even in automatic mode.
	r := httptest.NewRequest("POST", "/v1/embeddings", strings.NewReader(`{"model":"deepseek-v4-flash","input":"text"}`))
	r.Header.Set("Authorization", "Bearer client-key")
	w = httptest.NewRecorder()
	p.ServeOpenAI(w, r)
	if w.Code == 200 || w.Header().Get("X-Aisense-Routing") != "" {
		t.Fatal("automatic chat fallback changed a different API operation")
	}
}
