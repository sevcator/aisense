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

func TestParallelSearchReservesDeadlineForBackupOfKnownSlowRoute(t *testing.T) {
	var firstCalls, backupCalls atomic.Int32
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		firstCalls.Add(1)
		<-r.Context().Done()
	}))
	defer first.Close()
	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backupCalls.Add(1)
		io.WriteString(w, parallelReply)
	}))
	defer backup.Close()
	p := protocolGateway(t,
		&config.Upstream{ID: "known", Enabled: true, Priority: 1, AuthMode: "none", BaseURL: first.URL, Models: []string{"glm-5.3"}},
		&config.Upstream{ID: "backup", Enabled: true, Priority: 2, AuthMode: "none", BaseURL: backup.URL, Models: []string{"glm-5.3"}})
	enableParallelSearch(t, p)
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Routing.RequestStartTimeoutSeconds = 2
		c.Routing.ResponseStartTimeoutSeconds = 1
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	p.Health.RecordLatency(p.Cfg.Get().Upstreams[0], "glm-5.3", 2*time.Second)
	w := exactRequest(p, "openai", parallelBody)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "hello") || firstCalls.Load() != 1 || backupCalls.Load() != 1 {
		t.Fatalf("known startup latency consumed the whole search: status=%d first=%d backup=%d", w.Code, firstCalls.Load(), backupCalls.Load())
	}
}

func TestParallelLeadRespectsClientDeadline(t *testing.T) {
	up := &config.Upstream{ID: "known", Enabled: true, AuthMode: "none", BaseURL: "https://fixture.invalid", Models: []string{"m"}}
	p := protocolGateway(t, up)
	p.Health.RecordLatency(up, "m", 2*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil).WithContext(ctx)
	if delay := p.parallelStartDelay(r, up, "m", nil); delay <= 0 || delay > 100*time.Millisecond {
		t.Fatalf("backup would miss the client deadline: %s", delay)
	}
	if delay := p.parallelStartDelay(r.Clone(context.Background()), up, "m", nil); delay != 3250*time.Millisecond {
		t.Fatalf("unbounded search lost learned startup protection: %s", delay)
	}
}

func TestFastestRawModelAliasWinsOverLatestSuccess(t *testing.T) {
	const model, slow, fast = "glm-5.3-flash", "first/glm-5.3-flash", "second/GLM-5.3-Flash"
	for _, restart := range []bool{false, true} {
		t.Run(map[bool]string{false: "memory", true: "restart"}[restart], func(t *testing.T) {
			var sent atomic.Value
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sent.Store(modelOf(r))
				io.WriteString(w, openaiReply)
			}))
			defer api.Close()
			up := &config.Upstream{ID: "same-endpoint", Enabled: true, AuthMode: "none", BaseURL: api.URL,
				Models: []string{model}, ModelAliases: map[string][]string{model: {slow, fast}}}
			p := protocolGateway(t, up)
			up = p.Cfg.Get().Upstreams[0]
			p.Health.RecordLatency(up, slow, 1200*time.Millisecond)
			p.Health.RecordLatency(up, fast, 10*time.Millisecond)
			p.setCachedUpstream("openai", model, up, "", fast)
			p.setCachedUpstream("openai", model, up, "", slow)
			p.rememberModelRoute(up, model, false, nil, slow)
			if restart {
				manager, err := config.Load(p.Cfg.Path())
				if err != nil {
					t.Fatal(err)
				}
				p = New(manager, p.Store)
				t.Cleanup(p.CloseTestConnections)
			}
			w := exactRequest(p, "openai", `{"model":"glm-5.3-flash","messages":[]}`)
			if w.Code != 200 || sent.Load() != fast {
				t.Fatalf("latest success hid a faster raw route: status=%d raw=%v", w.Code, sent.Load())
			}
		})
	}
}

func TestParallelWorkerDoesNotReorderOtherEndpoints(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, openaiReply) }))
	defer api.Close()
	ups := []*config.Upstream{{ID: "worker", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: []string{"m"}}}
	for _, id := range []string{"a", "b", "c"} {
		ups = append(ups, &config.Upstream{ID: id, Enabled: true, AuthMode: "none", BaseURL: "https://" + id + ".invalid", Models: []string{"m"}})
	}
	p := protocolGateway(t, ups...)
	current := p.Cfg.Get().Upstreams
	if got := p.Health.Order(current[1:], "m")[0].ID; got != "a" {
		t.Fatalf("unexpected initial order: %s", got)
	}
	ctx := context.WithValue(context.Background(), parallelVisitKey{}, providerVisit{up: current[0]})
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[]}`)).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer client-key")
	w := httptest.NewRecorder()
	p.ServeOpenAI(w, r)
	if w.Code != 200 {
		t.Fatalf("worker failed: %d", w.Code)
	}
	if got := p.Health.Order(current[1:], "m")[0].ID; got != "b" {
		t.Fatalf("a single-endpoint worker advanced global routing: next=%s", got)
	}
}

func TestFastestRawModelAliasPreservesRestrictionsAndModes(t *testing.T) {
	const model, remembered = "glm-5.3-flash", "first/glm-5.3-flash"
	for _, condition := range []string{"blocked", "cooling", "thinking", "variant"} {
		t.Run(condition, func(t *testing.T) {
			fast := "second/glm-5.3-flash"
			if condition == "thinking" {
				fast += "-thinking"
			}
			if condition == "variant" {
				fast += "-low"
			}
			var sent atomic.Value
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sent.Store(modelOf(r))
				io.WriteString(w, openaiReply)
			}))
			defer api.Close()
			up := &config.Upstream{ID: "same-endpoint", Enabled: true, AuthMode: "swap", APIKeys: []string{"fixture"}, BaseURL: api.URL,
				Models: []string{model}, ModelAliases: map[string][]string{model: {remembered, fast}}}
			if condition == "blocked" {
				up.KeyBlockedModels = map[string][]string{config.KeyFingerprint("fixture"): {fast}}
			}
			p := protocolGateway(t, up)
			up = p.Cfg.Get().Upstreams[0]
			p.Health.RecordLatency(up, remembered, 1200*time.Millisecond)
			p.Health.RecordLatency(up, fast, 10*time.Millisecond)
			p.rememberModelRoute(up, model, false, nil, remembered)
			if condition == "cooling" {
				p.markModelCredentialFailure(up, "fixture", fast)
			}
			w := exactRequest(p, "openai", `{"model":"glm-5.3-flash","messages":[]}`)
			if w.Code != 200 || sent.Load() != remembered {
				t.Fatalf("timing preference bypassed %s: status=%d raw=%v", condition, w.Code, sent.Load())
			}
		})
	}
}

func TestDeadlineBackupDoesNotInterruptKnownRouteOrStartedStream(t *testing.T) {
	var backupCalls atomic.Int32
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		select {
		case <-time.After(1200 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"model\":\"glm-5.3\",\"choices\":[{\"delta\":{\"reasoning_content\":\"checking\",\"content\":\"hello\"}}]}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-time.After(1200 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer first.Close()
	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backupCalls.Add(1)
		w.WriteHeader(404)
		io.WriteString(w, `{"error":{"message":"model not found"}}`)
	}))
	defer backup.Close()
	p := protocolGateway(t,
		&config.Upstream{ID: "known", Enabled: true, AuthMode: "none", BaseURL: first.URL, Models: []string{"glm-5.3"}},
		&config.Upstream{ID: "backup", Enabled: true, AuthMode: "none", BaseURL: backup.URL, Models: []string{"glm-5.3"}})
	enableParallelSearch(t, p)
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Routing.RequestStartTimeoutSeconds = 2
		c.Routing.ResponseStartTimeoutSeconds = 1
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	p.Health.RecordLatency(p.Cfg.Get().Upstreams[0], "glm-5.3", 2*time.Second)
	w := exactRequest(p, "openai", `{"model":"glm-5.3","stream":true,"messages":[{"role":"user","content":"Reply with hello."}]}`)
	if w.Code != 200 || backupCalls.Load() == 0 || !strings.Contains(w.Body.String(), "hello") || !strings.Contains(w.Body.String(), "[DONE]") {
		t.Fatalf("backup interrupted the original route or its started stream: status=%d backups=%d", w.Code, backupCalls.Load())
	}
}

func TestParallelWorkerRechecksEndpointEditsAndModelPolicy(t *testing.T) {
	for _, change := range []string{"disabled", "endpoint", "blocked"} {
		t.Run(change, func(t *testing.T) {
			p := protocolGateway(t, &config.Upstream{ID: "worker", Enabled: true, AuthMode: "none", BaseURL: "https://fixture.invalid", Models: []string{"m"}})
			old := p.Cfg.Get().Upstreams[0]
			r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
			r = r.WithContext(context.WithValue(r.Context(), parallelVisitKey{}, providerVisit{up: old}))
			if err := p.Cfg.Update(func(c *config.Config) error {
				switch change {
				case "disabled":
					c.Upstreams[0].Enabled = false
				case "endpoint":
					c.Upstreams[0].BaseURL = "https://changed.invalid"
				case "blocked":
					c.Upstreams[0].BlockedModels = []string{"m"}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if candidates := p.modelSearchCandidates(r, "openai", "m", nil, true); len(candidates) != 0 {
				t.Fatalf("worker reused an endpoint after %s", change)
			}
		})
	}
}

func BenchmarkParallelWorkerCandidateSelection(b *testing.B) {
	p, manager := benchGateway(b)
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	r = r.WithContext(context.WithValue(r.Context(), parallelVisitKey{}, providerVisit{up: manager.Get().Upstreams[0]}))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if candidates := p.modelSearchCandidates(r, "openai", "shared-model", nil, true); len(candidates) != 1 {
			b.Fatal("worker did not select its assigned endpoint")
		}
	}
}
