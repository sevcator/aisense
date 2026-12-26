package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"aisense/internal/config"
)

func TestFasterEndpointDependsOnRequestedModelAfterRestart(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	provider := func(id string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			calls = append(calls, id)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, openaiReply)
		}))
	}
	a, b := provider("a"), provider("b")
	defer a.Close()
	defer b.Close()
	upA := &config.Upstream{ID: "a", BaseURL: a.URL, AuthMode: "none", Enabled: true, Priority: 100, Models: []string{"alpha", "beta"}}
	upB := &config.Upstream{ID: "b", BaseURL: b.URL, AuthMode: "none", Enabled: true, Priority: 1, Models: []string{"alpha", "beta"}}
	p := protocolGateway(t, upA, upB)
	p.Health.RecordLatency(upA, "alpha", 100*time.Millisecond)
	p.Health.RecordLatency(upB, "alpha", 5*time.Second)
	p.Health.RecordLatency(upA, "beta", 5*time.Second)
	p.Health.RecordLatency(upB, "beta", 100*time.Millisecond)
	if err := p.Cfg.SavePerformance(p.Health.PerformanceSnapshot()); err != nil {
		t.Fatal(err)
	}
	reloaded, err := config.Load(p.Cfg.Path())
	if err != nil {
		t.Fatal(err)
	}
	fresh := New(reloaded, p.Store)
	t.Cleanup(fresh.CloseTestConnections)
	for _, model := range []string{"alpha", "beta"} {
		if w := protocolRequest(fresh, "openai", `{"model":"`+model+`","messages":[]}`); w.Code != 200 {
			t.Fatalf("%s: %d %s", model, w.Code, w.Body.String())
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 2 || calls[0] != "a" || calls[1] != "b" {
		t.Fatal("timings crossed model or endpoint boundaries", calls)
	}
}

func TestThinkingTimingIsAvailableWhileStreamIsStillOpen(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"thinking\"}}]}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		io.WriteString(w, openaiStream)
	}))
	defer api.CloseClientConnections()
	defer api.Close()
	up := &config.Upstream{ID: "up", BaseURL: api.URL, AuthMode: "none", Enabled: true, Models: []string{"m"}}
	p := protocolGateway(t, up)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m","stream":true,"messages":[]}`)).WithContext(ctx)
		r.Header.Set("Authorization", "Bearer client-key")
		p.ServeOpenAI(httptest.NewRecorder(), r)
	}()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			t.Fatal("stream finished before it was released")
		case <-deadline.C:
			t.Fatal("thinking did not train startup timing before stream completion")
		case <-ticker.C:
			if got := p.Health.StartTiming(up, "m"); got.Samples == 1 {
				key := p.Health.KeyHitchance(up, "m", config.KeyFingerprint(""))
				if key.Percent == nil || *key.Percent != 100 || key.Samples != 1 {
					t.Fatal("thinking did not update key hitchance while the stream was open", key)
				}
				if got.Latency > time.Second {
					t.Fatal("startup included the open stream duration", got)
				}
				if p.Health.PerformanceSnapshot()[up.ID].Models["m"].ActionMS != 0 {
					t.Fatal("invented an actionable answer")
				}
				cancel()
				<-done
				if key := p.Health.KeyHitchance(up, "m", config.KeyFingerprint("")); key.Percent == nil || *key.Percent != 100 || key.Samples != 1 {
					t.Fatal("caller cancellation damaged useful thinking evidence", key)
				}
				return
			}
		}
	}
}

func TestInvalidSuccessfulBodiesDoNotTrainStartupTiming(t *testing.T) {
	for _, body := range []string{`<html>login</html>`, `{"error":{"message":"unavailable"}}`} {
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) }))
		up := &config.Upstream{ID: "up", BaseURL: api.URL, AuthMode: "none", Enabled: true, Models: []string{"m"}}
		p := protocolGateway(t, up)
		p.Cfg.Update(func(c *config.Config) error { c.Routing.RequestStartTimeoutSeconds = 0; return nil })
		if w := protocolRequest(p, "openai", `{"model":"m","messages":[]}`); w.Code == 200 {
			t.Fatal("invalid answer accepted")
		}
		if got := p.Health.StartTiming(up, "m"); got.Samples != 0 {
			t.Fatal("invalid answer trained timing", got)
		}
		api.Close()
	}
}
