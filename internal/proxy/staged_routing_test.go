package proxy

import (
	"context"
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

func TestStagedRoutingDiscoveryBudgetAppliesBeforeParallelWorkerStarts(t *testing.T) {
	up := &config.Upstream{ID: "pool", Enabled: true, BaseURL: "https://fixture.invalid", AuthMode: "none", Models: []string{"m"}}
	p := protocolGateway(t, up)
	if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.ResponseStartTimeoutSeconds = 20; return nil }); err != nil {
		t.Fatal(err)
	}
	for _, parallel := range []bool{false, true} {
		for _, cycle := range []int{1, 2} {
			for _, proven := range []bool{false, true} {
				visit := providerVisit{up: up, pinned: true, rawModel: "m", history: historyUntested}
				if proven {
					visit.stage, visit.history = verifiedCredentials, historyWorking
				}
				ctx := context.WithValue(context.Background(), searchCycleKey{}, cycle)
				if parallel {
					ctx = context.WithValue(ctx, parallelVisitKey{}, visit)
				} else {
					ctx = context.WithValue(ctx, credentialVisitKey{}, visit)
				}
				r := withStartRoute(httptest.NewRequest("POST", "/v1/chat/completions", nil).WithContext(ctx), up, "m")
				want := 20 * time.Second
				if cycle == 1 && !proven {
					want = untestedFirstAttemptTime
				}
				if got := p.adaptiveStartTimeout(r, 32); got != want {
					t.Fatalf("parallel=%v cycle=%d proven=%v: startup allowance=%s, want %s", parallel, cycle, proven, got, want)
				}
			}
		}
	}
}

func TestStagedRoutingKeepsHistoricalSuccessAheadOfUntestedKeys(t *testing.T) {
	up := &config.Upstream{ID: "pool", Enabled: true, BaseURL: "https://fixture.invalid", AuthMode: "swap", Models: []string{"m"}, APIKeys: []string{"failed", "untested", "working"}}
	p := protocolGateway(t, up)
	p.setCachedUpstream("openai", "m", up, "working", "m")
	p.Health.RecordKeyResponse(up, "m", config.KeyFingerprint("working"), time.Now().Add(-time.Minute), time.Second)
	p.Health.RecordKeyResponse(up, "m", config.KeyFingerprint("working"), time.Now().Add(-time.Second), 0)
	p.Health.RecordKeyResponse(up, "m", config.KeyFingerprint("failed"), time.Now().Add(-time.Hour), 0)
	visits := p.providerVisits("openai", "m", p.Cfg.Get().Upstreams, nil, &attemptSummary{})
	if len(visits) != 3 || visits[0].key != "working" || visits[1].key != "untested" || visits[2].key != "failed" {
		var order []string
		for _, visit := range visits {
			order = append(order, visit.key)
		}
		t.Fatal("history was discarded by a later failed attempt", order)
	}
}

func TestStagedRoutingRetriesUntestedBeforeHistoricalFailures(t *testing.T) {
	var unknownCalls, deadCalls atomic.Int32
	unknown := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if unknownCalls.Add(1) == 1 {
			w.WriteHeader(503)
			io.WriteString(w, `{"error":{"message":"temporary server failure"}}`)
			return
		}
		io.WriteString(w, openaiReply)
	}))
	defer unknown.Close()
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deadCalls.Add(1)
		io.WriteString(w, openaiReply)
	}))
	defer dead.Close()
	a := &config.Upstream{ID: "untested", Enabled: true, Type: "openai", BaseURL: unknown.URL, AuthMode: "none", Models: []string{"m"}}
	b := &config.Upstream{ID: "dead", Enabled: true, Type: "openai", BaseURL: dead.URL, AuthMode: "none", Models: []string{"m"}}
	p := protocolGateway(t, b, a)
	p.Health.RecordKeyResponse(b, "m", config.KeyFingerprint(""), time.Now().Add(-time.Hour), 0)
	w := exactRequest(p, "openai", `{"model":"m","messages":[]}`)
	if w.Code != 200 || unknownCalls.Load() != 2 || deadCalls.Load() != 0 {
		t.Fatalf("a historically failed endpoint ran before untested recovery: status=%d untested=%d dead=%d", w.Code, unknownCalls.Load(), deadCalls.Load())
	}
}

func TestStagedRoutingDoesNotHedgeIntoDeadRoutesWhileWorkingRouteIsPending(t *testing.T) {
	var deadCalls atomic.Int32
	working := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(650 * time.Millisecond):
			io.WriteString(w, parallelReply)
		case <-r.Context().Done():
		}
	}))
	defer working.Close()
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deadCalls.Add(1)
		io.WriteString(w, parallelReply)
	}))
	defer dead.Close()
	a := &config.Upstream{ID: "working", Enabled: true, BaseURL: working.URL, AuthMode: "none", Models: []string{"glm-5.3"}}
	b := &config.Upstream{ID: "dead", Enabled: true, BaseURL: dead.URL, AuthMode: "none", Models: []string{"glm-5.3"}}
	p := protocolGateway(t, a, b)
	enableParallelSearch(t, p)
	p.setCachedUpstream("openai", "glm-5.3", a, "", "glm-5.3")
	p.Health.RecordKeyResponse(a, "glm-5.3", config.KeyFingerprint(""), time.Now().Add(-time.Minute), time.Millisecond)
	p.Health.RecordKeyResponse(b, "glm-5.3", config.KeyFingerprint(""), time.Now().Add(-time.Hour), 0)
	w := exactRequest(p, "openai", parallelBody)
	if w.Code != 200 || deadCalls.Load() != 0 {
		t.Fatal("a failed endpoint raced a working candidate", w.Code, deadCalls.Load())
	}
}

func TestStagedRoutingStopsRepeatedFailuresBeforeLongDeadline(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(503)
		io.WriteString(w, `{"error":{"message":"server unavailable"}}`)
	}))
	defer api.Close()
	p := protocolGateway(t, &config.Upstream{ID: "down", Enabled: true, Type: "openai", BaseURL: api.URL, AuthMode: "none", Models: []string{"m"}})
	if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.RequestStartTimeoutSeconds = 30; return nil }); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[]}`)).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer client-key")
	r.Header.Set("X-Aisense-Routing", "exact")
	w := httptest.NewRecorder()
	started := time.Now()
	p.ServeOpenAI(w, r)
	if w.Code != 503 || calls.Load() > fallbackRoutingCycles || time.Since(started) > 2*time.Second {
		t.Fatalf("failed combinations kept retrying until the outer timeout: status=%d calls=%d elapsed=%s", w.Code, calls.Load(), time.Since(started))
	}
}

func TestStagedRoutingDoesNotTreatRejectedStartAsWorkingHistory(t *testing.T) {
	bad := &config.Upstream{ID: "rejected", Enabled: true, BaseURL: "https://rejected.invalid", AuthMode: "none", Models: []string{"m"}}
	unknown := &config.Upstream{ID: "untested", Enabled: true, BaseURL: "https://untested.invalid", AuthMode: "none", Models: []string{"m"}}
	p := protocolGateway(t, bad, unknown)
	attempted := time.Now().Add(-time.Minute)
	p.Health.RecordKeyResponse(bad, "m", config.KeyFingerprint(""), attempted, 100*time.Millisecond)
	p.Health.RejectKeyResponse(bad, "m", config.KeyFingerprint(""), attempted)
	visits := p.providerVisits("openai", "m", p.Cfg.Get().Upstreams, nil, &attemptSummary{})
	if len(visits) != 2 || visits[0].up.ID != "untested" || chanceClass(visits[1]) != 2 {
		t.Fatal("an invalid response retained working-route priority")
	}
}

func TestStagedRoutingDoesNotSleepForMinuteCooldown(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(429)
		io.WriteString(w, `{"error":{"message":"requests per minute exceeded"}}`)
	}))
	defer api.Close()
	up := &config.Upstream{ID: "limited", Enabled: true, Type: "openai", BaseURL: api.URL, AuthMode: "none", Models: []string{"m"}}
	p := protocolGateway(t, up)
	p.setCachedUpstream("openai", "m", up, "", "m")
	p.Health.RecordKeyResponse(up, "m", config.KeyFingerprint(""), time.Now().Add(-time.Minute), time.Second)
	if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.RequestStartTimeoutSeconds = 75; return nil }); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	w := exactRequest(p, "openai", `{"model":"m","messages":[]}`)
	if w.Code != 503 || calls.Load() != 1 || time.Since(started) > time.Second {
		t.Fatalf("automatic recovery slept through a long provider window: status=%d calls=%d elapsed=%s", w.Code, calls.Load(), time.Since(started))
	}
}

func TestStagedRoutingSharesLastResortBudgetAcrossDeadEndpoints(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer api.Close()
	var upstreams []*config.Upstream
	for index := range 12 {
		upstreams = append(upstreams, &config.Upstream{ID: fmt.Sprint(index), Enabled: true, Type: "openai", BaseURL: api.URL + "/" + fmt.Sprint(index), AuthMode: "none", Models: []string{"m"}})
	}
	p := protocolGateway(t, upstreams...)
	enableParallelSearch(t, p)
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Routing.RequestStartTimeoutSeconds = 0
		c.Routing.ResponseStartTimeoutSeconds = 20
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, up := range upstreams {
		p.Health.RecordKeyResponse(up, "m", config.KeyFingerprint(""), time.Now().Add(-time.Hour), 0)
	}
	started := time.Now()
	w := exactRequest(p, "openai", `{"model":"m","messages":[{"role":"user","content":"OK"}]}`)
	if w.Code != 503 || time.Since(started) > lastResortSearchTime+2*time.Second || calls.Load() >= 12 {
		t.Fatalf("dead endpoints each received a fresh long allowance: status=%d calls=%d elapsed=%s", w.Code, calls.Load(), time.Since(started))
	}
}

func TestStagedRoutingLastResortCanRecoverAndFinishItsStream(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		time.Sleep(100 * time.Millisecond)
		io.WriteString(w, "data: {\"model\":\"m\",\"choices\":[{\"delta\":{\"content\":\"OK\"}}]}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-time.After(2200 * time.Millisecond):
			io.WriteString(w, "data: [DONE]\n\n")
		case <-r.Context().Done():
		}
	}))
	defer api.Close()
	up := &config.Upstream{ID: "recovered", Enabled: true, BaseURL: api.URL, AuthMode: "none", Models: []string{"m"}}
	p := protocolGateway(t, up)
	p.Health.RecordKeyResponse(up, "m", config.KeyFingerprint(""), time.Now().Add(-time.Hour), 0)
	if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.RequestStartTimeoutSeconds = 1; return nil }); err != nil {
		t.Fatal(err)
	}
	w := exactRequest(p, "openai", `{"model":"m","stream":true,"messages":[]}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "[DONE]") {
		t.Fatal("a last-resort startup deadline truncated an accepted stream", w.Code)
	}
}
