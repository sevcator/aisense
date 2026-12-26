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

func TestHitchanceQueueChoosesKeysAcrossEndpoints(t *testing.T) {
	var used atomic.Value
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		used.Store(r.Header.Get("Authorization"))
		io.WriteString(w, parallelReply)
	}))
	defer api.Close()
	a := &config.Upstream{ID: "first", Enabled: true, BaseURL: api.URL + "/a", AuthMode: "swap", APIKeys: []string{"a-slow", "a-fast"}, Models: []string{"glm-5.3"}, Priority: 1}
	b := &config.Upstream{ID: "second", Enabled: true, BaseURL: api.URL + "/b", AuthMode: "swap", APIKeys: []string{"b-fastest"}, Models: []string{"glm-5.3"}, Priority: 2}
	p := protocolGateway(t, a, b)
	for _, entry := range []struct {
		up    *config.Upstream
		key   string
		delay time.Duration
	}{{a, "a-slow", 22 * time.Second}, {a, "a-fast", 8 * time.Second}, {b, "b-fastest", 3 * time.Second}} {
		p.Health.RecordKeyResponse(entry.up, "glm-5.3", config.KeyFingerprint(entry.key), time.Now().Add(-time.Minute), entry.delay)
	}
	w := exactRequest(p, "openai", parallelBody)
	if w.Code != 200 || used.Load() != "Bearer b-fastest" {
		t.Fatalf("global key hitchance was ignored: status=%d key=%v", w.Code, used.Load())
	}
}

func TestHitchanceEquivalentRawAliasesUseSelectedKeyTiming(t *testing.T) {
	const slow, fast = "first/glm-5.3", "second/glm-5.3"
	var sent atomic.Value
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent.Store(modelOf(r))
		io.WriteString(w, parallelReply)
	}))
	defer api.Close()
	up := &config.Upstream{ID: "up", Enabled: true, BaseURL: api.URL, AuthMode: "swap", APIKeys: []string{"a", "b"}, Models: []string{"glm-5.3"}, ModelAliases: map[string][]string{"glm-5.3": {slow, fast}}}
	p := protocolGateway(t, up)
	p.Health.RecordLatency(up, slow, time.Millisecond)
	p.Health.RecordLatency(up, fast, time.Second)
	p.Health.RecordKeyResponse(up, slow, config.KeyFingerprint("a"), time.Now().Add(-time.Minute), 20*time.Second)
	p.Health.RecordKeyResponse(up, fast, config.KeyFingerprint("a"), time.Now().Add(-time.Minute), 2*time.Second)
	if w := exactRequest(p, "openai", parallelBody); w.Code != 200 || sent.Load() != fast {
		t.Fatal("endpoint latency overrode the selected key's raw-model measurements", w.Code, sent.Load())
	}
}

func TestHitchanceRejectedModelCannotTrainPositiveTiming(t *testing.T) {
	wrong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"model":"other-model","choices":[{"message":{"role":"assistant","content":"OK"}}]}`)
	}))
	defer wrong.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, parallelReply) }))
	defer good.Close()
	a := &config.Upstream{ID: "wrong", Enabled: true, BaseURL: wrong.URL, AuthMode: "none", Models: []string{"glm-5.3"}, Priority: 1}
	b := &config.Upstream{ID: "good", Enabled: true, BaseURL: good.URL, AuthMode: "none", Models: []string{"glm-5.3"}, Priority: 2}
	p := protocolGateway(t, a, b)
	enableParallelSearch(t, p)
	if w := exactRequest(p, "openai", parallelBody); w.Code != 200 || strings.Contains(w.Body.String(), "other-model") {
		t.Fatal("substituted model won the search", w.Code)
	}
	if score := p.Health.KeyHitchance(a, "glm-5.3", config.KeyFingerprint("")); score.Percent == nil || *score.Percent != 0 || score.Samples != 0 {
		t.Fatal("rejected model trained a successful first-output sample", score)
	}
}

func TestHitchancePendingQueueReordersAfterConcurrentFailure(t *testing.T) {
	a := &config.Upstream{ID: "a", Enabled: true, BaseURL: "https://a.invalid", AuthMode: "none", Models: []string{"glm-5.3"}}
	b := &config.Upstream{ID: "b", Enabled: true, BaseURL: "https://b.invalid", AuthMode: "none", Models: []string{"glm-5.3"}}
	p := protocolGateway(t, a, b)
	fp := config.KeyFingerprint("")
	p.Health.RecordKeyResponse(a, "glm-5.3", fp, time.Now().Add(-time.Minute), 2*time.Second)
	p.Health.RecordKeyResponse(b, "glm-5.3", fp, time.Now().Add(-time.Minute), 12*time.Second)
	visits := p.providerVisits("openai", "glm-5.3", p.Cfg.Get().Upstreams, nil, &attemptSummary{})
	jobs := []parallelJob{{visit: visits[0]}, {visit: visits[1]}}
	p.Health.RecordKeyResponse(a, "glm-5.3", fp, time.Now().Add(-time.Second), 0)
	if index := p.pendingKeyJob(jobs, 0, map[string]bool{}, 0); index != 1 {
		t.Fatal("pending queue retained a newly failed key ahead of a working endpoint", index)
	}
}

func TestHitchanceResponseProbesMeasureFirstOutputAndRecoverFailures(t *testing.T) {
	var fail atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			w.WriteHeader(503)
			io.WriteString(w, `{"error":{"message":"unavailable"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"model\":\"glm-5.3\",\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(60 * time.Millisecond)
		io.WriteString(w, "data: {\"model\":\"glm-5.3\",\"choices\":[{\"delta\":{\"reasoning_content\":\"thinking\"}}]}\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(250 * time.Millisecond)
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer api.Close()
	up := &config.Upstream{ID: "up", Enabled: true, BaseURL: api.URL, AuthMode: "swap", APIKeys: []string{"probe"}, Models: []string{"glm-5.3"}}
	p := protocolGateway(t, up)
	for i, failed := range []bool{false, true, false} {
		fail.Store(failed)
		resp, err := p.TestRequest(context.Background(), up, "probe", "chat/completions", []byte(parallelBody))
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		score := p.Health.KeyHitchance(up, "glm-5.3", config.KeyFingerprint("probe"))
		if score.Percent == nil || failed && *score.Percent != 0 || !failed && *score.Percent != 100 {
			t.Fatal("probe did not update failure/recovery state", i, score)
		}
		if !failed && (score.AverageMS == nil || *score.AverageMS < 40 || *score.AverageMS > 220) {
			t.Fatal("probe counted headers or full stream duration instead of thinking", score)
		}
	}
}

func BenchmarkHitchanceQueueLargeKeyPool(b *testing.B) {
	p, manager := newBenchGateway(b, func(c *config.Config) {
		for i := 0; i < 20; i++ {
			up := &config.Upstream{ID: fmt.Sprint(i), Enabled: true, BaseURL: fmt.Sprintf("https://fixture-%d.invalid", i), AuthMode: "swap", Models: []string{"glm-5.3"}}
			for k := 0; k < 32; k++ {
				up.APIKeys = append(up.APIKeys, fmt.Sprint(k))
			}
			c.Upstreams = append(c.Upstreams, up)
		}
	})
	for _, up := range manager.Get().Upstreams {
		for _, key := range up.APIKeys {
			p.Health.RecordKeyResponse(up, "glm-5.3", config.KeyFingerprint(key), time.Now().Add(-time.Minute), 12*time.Second)
		}
	}
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		visits := p.providerVisits("openai", "glm-5.3", manager.Get().Upstreams, nil, &attemptSummary{})
		if len(visits) != 640 {
			b.Fatal("queue dropped configured keys", len(visits))
		}
	}
}

func TestKeySwitchResetsResponseTimerAndStartupBudget(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		time.Sleep(650 * time.Millisecond)
		if r.Header.Get("Authorization") == "Bearer first" {
			w.WriteHeader(500)
			io.WriteString(w, `{"error":{"message":"no available channel"}}`)
			return
		}
		io.WriteString(w, parallelReply)
	}))
	defer api.Close()
	up := &config.Upstream{ID: "up", Enabled: true, BaseURL: api.URL, AuthMode: "swap", APIKeys: []string{"first", "second"}, Models: []string{"glm-5.3"}}
	p := protocolGateway(t, up)
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Routing.ParallelUpstreams = 1
		c.Routing.ResponseStartTimeoutSeconds = 1
		c.Routing.RequestStartTimeoutSeconds = 4
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := exactRequest(p, "openai", parallelBody)
	if w.Code != 200 {
		t.Fatalf("second key inherited the first key's startup deadline: %d", w.Code)
	}
	s := p.Health.KeyHitchance(up, "glm-5.3", config.KeyFingerprint("second"))
	if s.AverageMS == nil || *s.AverageMS < 600 || *s.AverageMS > 1100 {
		t.Fatalf("second key inherited the first key's elapsed time: %+v", s)
	}
	bad := p.Health.KeyHitchance(up, "glm-5.3", config.KeyFingerprint("first"))
	if bad.Percent == nil || *bad.Percent != 0 {
		t.Fatal("failed key did not move to zero")
	}
	queue := p.providerVisits("openai", "glm-5.3", p.Cfg.Get().Upstreams, nil, &attemptSummary{})
	if len(queue) != 2 || queue[0].key != "second" {
		t.Fatal("failed key did not move below the working key")
	}
}

func TestKeyHitchanceDoesNotTreatErrorEnvelopeAsOutput(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"error":{"message":"upstream unavailable"}}`)
	}))
	defer api.Close()
	up := &config.Upstream{ID: "up", Enabled: true, BaseURL: api.URL, AuthMode: "none", Models: []string{"glm-5.3"}}
	p := protocolGateway(t, up)
	if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.RequestStartTimeoutSeconds = 0; return nil }); err != nil {
		t.Fatal(err)
	}
	w := exactRequest(p, "openai", parallelBody)
	if w.Code == 200 {
		t.Fatal("an error was delivered as a successful model response")
	}
	s := p.Health.KeyHitchance(up, "glm-5.3", config.KeyFingerprint(""))
	if s.Percent == nil || *s.Percent != 0 || s.AliveKeys != 0 {
		t.Fatal("error JSON invented an alive key")
	}
	if strings.Contains(w.Body.String(), "Bearer") {
		t.Fatal("credential leaked")
	}
}
