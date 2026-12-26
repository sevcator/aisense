package proxy

import (
	"bytes"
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

func TestEndpointSwitchingOverlapsLongAgentHistory(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "json", true: "stream"}[stream], func(t *testing.T) {
			body, _ := json.Marshal(map[string]any{
				"model": "glm-5.3", "stream": stream, "reasoning_effort": "high",
				"messages": []map[string]any{
					{"role": "user", "content": strings.Repeat("Synthetic conversation history. ", 11000)},
					{"role": "assistant", "content": nil, "tool_calls": []map[string]any{{"id": "fixture", "type": "function", "function": map[string]any{"name": "read", "arguments": `{}`}}}},
					{"role": "tool", "tool_call_id": "fixture", "content": "Synthetic result."},
					{"role": "user", "content": "Continue."},
				},
				"tools": []map[string]any{{"type": "function", "function": map[string]any{"name": "read", "parameters": map[string]any{"type": "object"}}}},
			})
			var firstCalls, backupCalls atomic.Int32
			slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				firstCalls.Add(1)
				<-r.Context().Done()
			}))
			defer slow.Close()
			good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got, _ := io.ReadAll(r.Body)
				if !bytes.Equal(got, body) {
					t.Error("switching changed the history or function calls")
				}
				backupCalls.Add(1)
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(w, "data: {\"model\":\"glm-5.3\",\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"fixture_next\",\"type\":\"function\",\"function\":{\"name\":\"read\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
				} else {
					io.WriteString(w, parallelReply)
				}
			}))
			defer good.Close()
			p := protocolGateway(t,
				&config.Upstream{ID: "silent", Enabled: true, Priority: 1, BaseURL: slow.URL, AuthMode: "none", Models: []string{"glm-5.3"}},
				&config.Upstream{ID: "working", Enabled: true, Priority: 2, BaseURL: good.URL, AuthMode: "none", Models: []string{"glm-5.3"}})
			enableParallelSearch(t, p)
			if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.RequestStartTimeoutSeconds = 1; return nil }); err != nil {
				t.Fatal(err)
			}
			w := exactRequest(p, "openai", string(body))
			if w.Code != 200 || firstCalls.Load() != 1 || backupCalls.Load() != 1 {
				t.Fatalf("long history stranded the working endpoint: status=%d first=%d backup=%d", w.Code, firstCalls.Load(), backupCalls.Load())
			}
			if stream && !strings.Contains(w.Body.String(), "tool_calls") {
				t.Fatal("the selected tool response did not reach the client")
			}
			if p.Health.FailureRank(p.Cfg.Get().Upstreams[0], "glm-5.3") != 0 {
				t.Fatal("canceling an unused history request damaged endpoint health")
			}
		})
	}
}

func TestEndpointSwitchingGivesProvenRecoveryAnEarlySlot(t *testing.T) {
	var knownCalls atomic.Int32
	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer silent.Close()
	working := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		knownCalls.Add(1)
		io.WriteString(w, parallelReply)
	}))
	defer working.Close()
	known := &config.Upstream{ID: "proven-recovery", Enabled: true, Priority: 10, BaseURL: working.URL, AuthMode: "none", Models: []string{"glm-5.3"}}
	p := protocolGateway(t, &config.Upstream{ID: "unknown-silent", Enabled: true, Priority: 1, BaseURL: silent.URL, AuthMode: "none", Models: []string{"glm-5.3"}}, known)
	enableParallelSearch(t, p)
	if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.RequestStartTimeoutSeconds = 1; return nil }); err != nil {
		t.Fatal(err)
	}
	p.setCachedUpstream("openai", "glm-5.3", known, "", "glm-5.3")
	p.Health.MarkFailure(known, "glm-5.3", routehealth.Model, time.Minute, "prior startup timeout")
	w := exactRequest(p, "openai", parallelBody)
	if w.Code != 200 || knownCalls.Load() != 1 {
		t.Fatalf("soft health penalty hid the only proven endpoint until the deadline: status=%d recovery=%d", w.Code, knownCalls.Load())
	}
}

func TestEndpointSwitchingRecoveryHonorsCredentialRestrictions(t *testing.T) {
	for _, restriction := range []string{"quota", "model-block", "rate-limit"} {
		t.Run(restriction, func(t *testing.T) {
			var knownCalls atomic.Int32
			silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				<-r.Context().Done()
			}))
			defer silent.Close()
			knownServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				knownCalls.Add(1)
				io.WriteString(w, parallelReply)
			}))
			defer knownServer.Close()
			good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, parallelReply) }))
			defer good.Close()
			known := &config.Upstream{ID: "restricted-known", Enabled: true, BaseURL: knownServer.URL, AuthMode: "swap", APIKeys: []string{"fixture"}, Models: []string{"glm-5.3"}}
			p := protocolGateway(t,
				&config.Upstream{ID: "silent", Enabled: true, Priority: 1, BaseURL: silent.URL, AuthMode: "none", Models: []string{"glm-5.3"}}, known,
				&config.Upstream{ID: "alternative", Enabled: true, Priority: 2, BaseURL: good.URL, AuthMode: "none", Models: []string{"glm-5.3"}})
			enableParallelSearch(t, p)
			p.setCachedUpstream("openai", "glm-5.3", known, "fixture", "glm-5.3")
			p.Health.MarkFailure(known, "glm-5.3", routehealth.Model, time.Minute, "prior failure")
			p.Health.RecordKeyResponse(known, "glm-5.3", config.KeyFingerprint("fixture"), time.Now().Add(-time.Minute), time.Second)
			switch restriction {
			case "quota":
				p.markUpstreamKeyFailure(known, "fixture", http.StatusPaymentRequired, nil)
			case "model-block":
				p.markModelCredentialFailure(known, "fixture", "glm-5.3")
			case "rate-limit":
				p.markCredentialFailure(known, "fixture", "glm-5.3", rateFailure(429, `{"error":{"message":"rate limit exceeded"}}`, "60"))
			}
			w := exactRequest(p, "openai", parallelBody)
			if w.Code != 200 || knownCalls.Load() != 0 {
				t.Fatalf("recovery bypassed %s: status=%d restricted_calls=%d", restriction, w.Code, knownCalls.Load())
			}
		})
	}
}

func TestEndpointSwitchingRecoveryPreservesRequestedVariant(t *testing.T) {
	var baseCalls atomic.Int32
	preferred := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		io.WriteString(w, parallelReply)
	}))
	defer preferred.Close()
	baseServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		baseCalls.Add(1)
		io.WriteString(w, parallelReply)
	}))
	defer baseServer.Close()
	base := &config.Upstream{ID: "known-base", Enabled: true, BaseURL: baseServer.URL, AuthMode: "none", Models: []string{"glm-5.3"}}
	p := protocolGateway(t, &config.Upstream{ID: "preferred", Enabled: true, BaseURL: preferred.URL, AuthMode: "none", Models: []string{"glm-5.3-fast"}}, base)
	enableParallelSearch(t, p)
	if err := p.Cfg.Update(func(c *config.Config) error { c.Models.FastMode = true; return nil }); err != nil {
		t.Fatal(err)
	}
	p.setCachedUpstream("openai", "glm-5.3", base, "", "glm-5.3")
	p.Health.MarkFailure(base, "glm-5.3", routehealth.Model, time.Minute, "prior timeout")
	w := protocolRequest(p, "openai", parallelBody)
	if w.Code != 200 || baseCalls.Load() != 0 {
		t.Fatalf("recovery displaced the requested fast variant: status=%d base=%d", w.Code, baseCalls.Load())
	}
}

func TestEndpointSwitchingLongHistoryKeepsTwoProviderConcurrencyBound(t *testing.T) {
	var active, maximum, calls atomic.Int32
	var upstreams []*config.Upstream
	for _, id := range []string{"a", "b", "c", "d"} {
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			calls.Add(1)
			n := active.Add(1)
			defer active.Add(-1)
			for old := maximum.Load(); n > old && !maximum.CompareAndSwap(old, n); old = maximum.Load() {
			}
			<-r.Context().Done()
		}))
		t.Cleanup(api.Close)
		upstreams = append(upstreams, &config.Upstream{ID: id, Enabled: true, BaseURL: api.URL, AuthMode: "none", Models: []string{"glm-5.3"}})
	}
	p := protocolGateway(t, upstreams...)
	enableParallelSearch(t, p)
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Routing.ParallelUpstreams = 4
		c.Routing.RequestStartTimeoutSeconds = 1
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	body := `{"model":"glm-5.3","messages":[{"role":"user","content":"` + strings.Repeat("x", 340<<10) + `"}]}`
	w := exactRequest(p, "openai", body)
	// The whole-request timeout adapts upward for large histories, so failed
	// providers can be retried in later batches. The invariant is that no more
	// than two large requests are in flight at once, not two attempts total.
	if w.Code != 504 || maximum.Load() != 2 || calls.Load() < 2 {
		t.Fatalf("large histories violated their concurrency bound: status=%d maximum=%d calls=%d", w.Code, maximum.Load(), calls.Load())
	}
	until := time.Now().Add(time.Second)
	for active.Load() > 0 && time.Now().Before(until) {
		time.Sleep(time.Millisecond)
	}
	if active.Load() != 0 {
		t.Fatal("deadline left large-history provider requests running")
	}
}
