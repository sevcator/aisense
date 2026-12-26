package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aisense/internal/config"
	"aisense/internal/routehealth"
)

func TestParallelSearchKeepsTryingOtherCredentialsAfterProviderError(t *testing.T) {
	var firstCalls, goodCalls atomic.Int32
	pool := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		if r.Header.Get("Authorization") == "Bearer first" {
			firstCalls.Add(1)
			w.WriteHeader(500)
			io.WriteString(w, `{"error":{"message":"No available channel in this group for this model", "type":"new_api_error"}}`)
			return
		}
		goodCalls.Add(1)
		io.WriteString(w, parallelReply)
	}))
	defer pool.Close()
	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer silent.Close()
	known := &config.Upstream{ID: "pool", Enabled: true, BaseURL: pool.URL, Priority: 1, AuthMode: "swap", APIKeys: []string{"first", "working"}, Models: []string{"glm-5.3"}}
	p := protocolGateway(t, known, &config.Upstream{ID: "silent", Enabled: true, BaseURL: silent.URL, Priority: 2, AuthMode: "none", Models: []string{"glm-5.3"}})
	enableParallelSearch(t, p)
	p.setCachedUpstream("openai", "glm-5.3", known, "first", "glm-5.3")
	if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.RequestStartTimeoutSeconds = 1; return nil }); err != nil {
		t.Fatal(err)
	}
	w := exactRequest(p, "openai", parallelBody)
	if w.Code != 200 || firstCalls.Load() != 1 || goodCalls.Load() != 1 {
		t.Fatalf("parallel endpoint rounds lost the next credential: status=%d failed=%d working=%d", w.Code, firstCalls.Load(), goodCalls.Load())
	}
}

func TestParallelSearchKeepsLongHistoryAfterOneMiBBoundary(t *testing.T) {
	body, _ := json.Marshal(map[string]any{"model": "glm-5.3", "messages": []map[string]string{{"role": "user", "content": strings.Repeat("Synthetic long history. ", 60000)}}, "tools": []map[string]any{{"type": "function", "function": map[string]any{"name": "read", "parameters": map[string]any{"type": "object"}}}}})
	var goodCalls atomic.Int32
	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.Copy(io.Discard, r.Body); <-r.Context().Done() }))
	defer silent.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got map[string]any
		if json.NewDecoder(r.Body).Decode(&got) != nil {
			t.Error("invalid forwarded history")
		}
		messages, _ := got["messages"].([]any)
		if len(messages) != 1 {
			t.Error("history was shortened")
		} else if m, ok := messages[0].(map[string]any); !ok || m["content"] != strings.Repeat("Synthetic long history. ", 60000) {
			t.Error("history was changed")
		}
		goodCalls.Add(1)
		io.WriteString(w, parallelReply)
	}))
	defer good.Close()
	p := protocolGateway(t, &config.Upstream{ID: "silent", Enabled: true, BaseURL: silent.URL, Priority: 1, AuthMode: "none", Models: []string{"glm-5.3"}}, &config.Upstream{ID: "working", Enabled: true, BaseURL: good.URL, Priority: 2, AuthMode: "none", Models: []string{"glm-5.3"}})
	enableParallelSearch(t, p)
	if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.RequestStartTimeoutSeconds = 1; return nil }); err != nil {
		t.Fatal(err)
	}
	w := exactRequest(p, "openai", string(body))
	if w.Code != 200 || goodCalls.Load() != 1 {
		t.Fatalf("history size silently disabled switching: status=%d backup=%d bytes=%d", w.Code, goodCalls.Load(), len(body))
	}
}

func TestFailingEndpointDoesNotKeepHealthyHedgeDelay(t *testing.T) {
	up := &config.Upstream{ID: "recovering", Enabled: true, BaseURL: "https://fixture.invalid", AuthMode: "none", Models: []string{"glm-5.3"}}
	p := protocolGateway(t, up)
	enableParallelSearch(t, p)
	p.Health.RecordLatency(up, "glm-5.3", 10*time.Second)
	r := withStartRoute(httptest.NewRequest("POST", "/v1/chat/completions", nil), up, "glm-5.3")
	budget := p.adaptiveStartTimeout(r, 100)
	p.Health.MarkFailure(up, "glm-5.3", routehealth.Model, time.Minute, "no available channel")
	if delay := p.parallelStartDelay(r, up, "glm-5.3", nil); delay != 50*time.Millisecond {
		t.Fatalf("failed endpoint retained a healthy lead: %s", delay)
	}
	if p.adaptiveStartTimeout(r, 100) != budget {
		t.Fatal("failure-based hedge lost the original provider startup allowance")
	}
}
