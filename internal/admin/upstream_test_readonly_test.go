package admin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aisense/internal/config"
	"aisense/internal/protocol"
)

func TestReadOnlyAvailabilityDoesNotRemoveKeysBlockModelsOrWarmHealth(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			io.WriteString(w, `{"data":[{"id":"gpt-good"},{"id":"gpt-missing"}]}`)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if batchProbe(w, r, body) {
			return
		}
		if strings.Contains(r.Header.Get("Authorization"), "rejected-key") {
			w.WriteHeader(401)
			io.WriteString(w, `{"error":{"message":"Invalid API key"}}`)
			return
		}
		if body["model"] == "gpt-missing" {
			w.WriteHeader(404)
			io.WriteString(w, `{"error":{"code":"model_not_found","message":"model not found"}}`)
			return
		}
		batchModelReply(w, body, protocol.Chat)
	}))
	defer api.Close()
	s, cfg := testServer(t)
	if err := cfg.Update(func(c *config.Config) error {
		c.Upstreams = []*config.Upstream{{ID: "up", Enabled: true, AuthMode: "swap", BaseURL: api.URL, APIKeys: []string{"working-key", "rejected-key"}, Models: []string{"gpt-good", "gpt-missing"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := cfg.Get()
	w := runBatch(t, s, `{"read_only":true,"checks":{"responses":true,"mode":"only_response","max_models":0},"confirm":true}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"changed":0`) || !strings.Contains(w.Body.String(), `"model":"gpt-good"`) || !strings.Contains(w.Body.String(), `"model":"gpt-missing"`) {
		t.Fatalf("read-only availability failed: %d %s", w.Code, w.Body.String())
	}
	if cfg.Get() != before {
		t.Fatal("read-only probes mutated configuration or health")
	}
	for _, task := range []string{"delete_invalid", "disable_invalid", "hide_invalid"} {
		w = runBatch(t, s, `{"read_only":true,"tasks":{"`+task+`":true},"confirm":true}`)
		if w.Code != 400 {
			t.Fatal("read-only request accepted a configuration task")
		}
	}
	// Even an internal caller with a populated destructive plan must stay read-only.
	in := upstreamTestRequest{ReadOnly: true}
	n, conflicts, err := s.commitUpstreamTests(context.Background(), before, in, []upstreamTestOutcome{{up: before.Upstreams[0], invalid: true, removeKeys: map[string]bool{"working-key": true}, blocked: map[string][]string{"fingerprint": {"gpt-good"}}}})
	if err != nil || n != 0 || len(conflicts) != 0 || cfg.Get() != before {
		t.Fatal("read-only commit was not inert")
	}
}

func TestReadOnlyAvailabilityDoesNotWaitForCatalogDiscovery(t *testing.T) {
	s, cfg := testServer(t)
	cfg.Update(func(c *config.Config) error { c.Upstreams = nil; return nil })
	s.discoveryRun.Lock()
	defer s.discoveryRun.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		s.testAllUpstreams(w, httptest.NewRequest("POST", "/", strings.NewReader(`{"read_only":true,"checks":{"models":true,"mode":"list_models"}}`)).WithContext(ctx))
		done <- w.Code
	}()
	select {
	case code := <-done:
		if code != 200 {
			t.Fatalf("read-only status=%d", code)
		}
	case <-time.After(time.Second):
		cancel()
		<-done
		t.Fatal("read-only scan waited for catalog discovery")
	}
}

func TestReadOnlyModelFilterChecksEveryMatchingVariantAndNoOtherFamily(t *testing.T) {
	seen := map[string]bool{}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			io.WriteString(w, `{"data":[{"id":"vendor/Gemma-3-27b"},{"id":"gemma-4-31b"},{"id":"diffusiongemma-26b"},{"id":"embeddinggemma-300m"},{"id":"gpt-5"}]}`)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if strings.HasSuffix(r.URL.Path, "/embeddings") {
			model, _ := body["model"].(string)
			seen[model] = true
			io.WriteString(w, `{"data":[{"embedding":[0.1,0.2,0.3]}]}`)
			return
		}
		if batchProbe(w, r, body) {
			return
		}
		model, _ := body["model"].(string)
		seen[model] = true
		batchModelReply(w, body, protocol.Chat)
	}))
	defer api.Close()
	s, cfg := testServer(t)
	cfg.Update(func(c *config.Config) error {
		c.Upstreams = []*config.Upstream{{ID: "up", Enabled: true, AuthMode: "none", BaseURL: api.URL}}
		return nil
	})
	w := runBatch(t, s, `{"read_only":true,"checks":{"responses":true,"mode":"only_response","max_models":0,"model_contains":"GEMMA"},"confirm":true}`)
	if w.Code != 200 || len(seen) != 4 || seen["gpt-5"] || !seen["embeddinggemma-300m"] || !seen["vendor/Gemma-3-27b"] || !seen["gemma-4-31b"] || !seen["diffusiongemma-26b"] {
		t.Fatalf("wrong filtered coverage: status=%d seen=%v", w.Code, seen)
	}
	if w = runBatch(t, s, `{"checks":{"responses":true,"mode":"only_response","model_contains":"gemma"},"confirm":true}`); w.Code != 400 {
		t.Fatal("filtered testing accepted a destructive scope")
	}
}
