package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"aisense/internal/config"
	"aisense/internal/modelalias"
)

func TestEquivalentModelNamesAutomaticallyShareEndpoints(t *testing.T) {
	var failed, answered atomic.Int32
	server := func(raw string, good bool) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Model string `json:"model"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Model != raw {
				t.Error("forwarding did not preserve the advertised model ID")
				w.WriteHeader(400)
				return
			}
			if !good {
				failed.Add(1)
				w.WriteHeader(404)
				io.WriteString(w, `{"error":{"message":"model not found"}}`)
				return
			}
			answered.Add(1)
			json.NewEncoder(w).Encode(map[string]any{"model": raw, "choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "OK"}}}})
		}))
	}
	a := server("opencode/glm-5.3-flash:free", false)
	defer a.Close()
	b := server("z-ai/glm-5.3-flash", true)
	defer b.Close()
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Models.AutomaticFallback = false
		c.Upstreams = []*config.Upstream{
			{ID: "a", Enabled: true, Priority: 1, AuthMode: "none", BaseURL: a.URL, Models: []string{"opencode/glm-5.3-flash:free"}},
			{ID: "b", Enabled: true, Priority: 2, AuthMode: "none", BaseURL: b.URL, Models: []string{"z-ai/glm-5.3-flash"}},
		}
	})
	ids := modelsListIDs(t, p)
	count := 0
	for _, id := range ids {
		if modelalias.FamilyKey(id) == modelalias.FamilyKey("glm-5.3-flash") {
			count++
			if id != "glm-5.3-flash" {
				t.Fatalf("unclean model name in list: %s", id)
			}
		}
	}
	if count != 1 {
		t.Fatalf("equivalent endpoint models were not grouped: %v", ids)
	}
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.3-flash","messages":[]}`))
	r.Header.Set("Authorization", "Bearer gateway-key")
	r.Header.Set("X-Aisense-Routing", "exact")
	w := httptest.NewRecorder()
	p.ServeOpenAI(w, r)
	if w.Code != 200 || failed.Load() != 1 || answered.Load() != 1 {
		t.Fatalf("clean model did not fail over between original raw IDs: status=%d first=%d second=%d", w.Code, failed.Load(), answered.Load())
	}
}

func TestCleanWeightNamesForwardOriginalFileIDs(t *testing.T) {
	for _, raw := range []string{"/models/Llama-3.1-8B-Instruct-Q8_0.gguf", `C:\models\Llama-3.1-8B-Instruct-Q8_0.gguf`, "llama-3.1-8b-instruct-q8_0.gguf"} {
		t.Run(raw, func(t *testing.T) {
			seen := []string{}
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen = append(seen, modelOf(r))
				json.NewEncoder(w).Encode(map[string]any{"model": raw, "choices": []any{map[string]any{"message": map[string]any{"content": "OK"}}}})
			}))
			defer api.Close()
			p, _ := newTestGateway(t, func(c *config.Config) {
				c.Upstreams = []*config.Upstream{{ID: "file", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: []string{raw}}}
			})
			clean := "llama-3.1-8b-instruct-q8_0"
			if !slices.Contains(modelsListIDs(t, p), clean) {
				t.Fatal("clean file model was not advertised")
			}
			r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"`+clean+`","messages":[]}`))
			r.Header.Set("Authorization", "Bearer gateway-key")
			r.Header.Set("X-Aisense-Routing", "exact")
			w := httptest.NewRecorder()
			p.ServeOpenAI(w, r)
			if w.Code != 200 || !slices.Equal(seen, []string{raw}) {
				t.Fatalf("weight-file ID was lost or an ID was fabricated: status=%d sent=%v", w.Code, seen)
			}
		})
	}
}

func TestEquivalentNameGroupsRespectClientAndUpstreamRestrictions(t *testing.T) {
	for _, where := range []string{"client", "upstream", "credential"} {
		t.Run(where, func(t *testing.T) {
			var calls atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); io.WriteString(w, openaiReply) }))
			defer api.Close()
			p, _ := newTestGateway(t, func(c *config.Config) {
				up := &config.Upstream{ID: "blocked", Enabled: true, AuthMode: "swap", APIKeys: []string{"fixture"}, BaseURL: api.URL, Models: []string{"opencode/glm-5.3-flash:free"}}
				c.Upstreams = []*config.Upstream{up}
				switch where {
				case "client":
					c.APIKeys[0].BlockedModels = []string{"glm-5.3-flash"}
				case "upstream":
					up.BlockedModels = []string{"glm-5.3-flash"}
				case "credential":
					up.KeyBlockedModels = map[string][]string{config.KeyFingerprint("fixture"): {"opencode/glm-5.3-flash:free"}}
				}
			})
			r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.3-flash","messages":[]}`))
			r.Header.Set("Authorization", "Bearer gateway-key")
			w := httptest.NewRecorder()
			p.ServeOpenAI(w, r)
			if w.Code == 200 || calls.Load() != 0 {
				t.Fatal("name cleanup bypassed a restriction")
			}
		})
	}
}

func TestEmbeddingWeightNameUsesOriginalPath(t *testing.T) {
	const raw = "./models/bge-m3-q8_0.gguf"
	seen := ""
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = modelOf(r)
		if r.URL.Path != "/v1/embeddings" {
			t.Errorf("operation changed: %s", r.URL.Path)
		}
		io.WriteString(w, `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}]}`)
	}))
	defer api.Close()
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{{ID: "embedding", Enabled: true, AuthMode: "none", BaseURL: api.URL + "/v1", Models: []string{raw}}}
	})
	r := httptest.NewRequest("POST", "/v1/embeddings", strings.NewReader(`{"model":"bge-m3-q8_0","input":"synthetic fixture"}`))
	r.Header.Set("Authorization", "Bearer gateway-key")
	w := httptest.NewRecorder()
	p.ServeOpenAI(w, r)
	if w.Code != 200 || seen != raw {
		t.Fatalf("embedding model name was not resolved: status=%d model=%q", w.Code, seen)
	}
}
