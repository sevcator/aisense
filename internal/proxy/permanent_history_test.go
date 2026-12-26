package proxy

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aisense/internal/config"
	"aisense/internal/responsehistory"
)

func historyFiles(t *testing.T, p *Proxy) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(responsehistory.Root(p.Cfg.Path()), "*", "*.vault"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestCachedDashboardHidesFailedKeyWithoutErasingWorkingHistory(t *testing.T) {
	up := &config.Upstream{ID: "up", Enabled: true, BaseURL: "https://fixture.invalid", Models: []string{"m"}, APIKeys: []string{"good", "failed"}}
	p := protocolGateway(t, up)
	p.setCachedUpstream("openai", "m", up, "good", "m")
	p.setCachedUpstream("openai", "m", up, "failed", "m")
	failedAt := time.Now()
	p.Health.RecordKeyResponse(up, "m", config.KeyFingerprint("failed"), failedAt, 0)
	if got := p.CachedUpstreams(); len(got) != 1 || got[0].KeyFingerprint != config.KeyFingerprint("good") {
		t.Fatal("failed key presented as a cached working route", got)
	}
	if len(p.successfulRouteEntries("openai", "m")) != 2 || len(p.Cfg.Get().CachedRoutes) != 2 {
		t.Fatal("failure erased permanent historical success")
	}
	if err := p.Cfg.SavePerformance(p.Health.PerformanceSnapshot()); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(p.Cfg.Path())
	if err != nil {
		t.Fatal(err)
	}
	fresh := New(loaded, p.Store)
	t.Cleanup(fresh.CloseTestConnections)
	if got := fresh.CachedUpstreams(); len(got) != 1 || got[0].KeyFingerprint != config.KeyFingerprint("good") {
		t.Fatal("failed key reappeared after restart", got)
	}
}

func TestDashboardHidesZeroHitchanceDespiteLaterCachePersistence(t *testing.T) {
	up := &config.Upstream{ID: "up", Enabled: true, BaseURL: "https://fixture.invalid", Models: []string{"m"}, APIKeys: []string{"failed"}}
	p := protocolGateway(t, up)
	p.Health.RecordKeyResponse(up, "m", config.KeyFingerprint("failed"), time.Now().Add(-time.Minute), 0)
	// Cache persistence time is not proof of a newer useful network response.
	// A legacy or delayed metadata write must not expose a 0% credential.
	p.setCachedUpstream("openai", "m", up, "failed", "m")
	if len(p.CachedUpstreams()) != 0 {
		t.Fatal("zero-hitchance credential appeared in the dashboard")
	}
	if len(p.successfulRouteEntries("openai", "m")) != 1 {
		t.Fatal("filtering the dashboard deleted historical proof")
	}
}

func TestCompletedNativeAndTranslatedRepliesAreArchived(t *testing.T) {
	for _, destination := range []string{"openai", "anthropic"} {
		t.Run(destination, func(t *testing.T) {
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, okCompletion)
			}))
			defer api.Close()
			p := protocolGateway(t, &config.Upstream{ID: "up", Enabled: true, BaseURL: api.URL, Models: []string{"m"}, APIKeys: []string{"synthetic-key"}})
			w := protocolRequest(p, destination, `{"model":"m","messages":[],"max_tokens":64}`)
			if w.Code != 200 {
				t.Fatalf("status=%d", w.Code)
			}
			files := historyFiles(t, p)
			if len(files) != 1 {
				t.Fatalf("expected one completed response, got %d", len(files))
			}
			var raw bytes.Buffer
			record, err := responsehistory.Read(files[0], &raw)
			if err != nil {
				t.Fatal(err)
			}
			if record.Model != "m" || record.UsedKey != "synthetic-key" || record.Upstream.BaseURL != api.URL || !strings.Contains(raw.String(), "choices") || record.StartMS <= 0 {
				t.Fatal("provider reply or route metadata missing from encrypted history")
			}
		})
	}
}

func TestStreamIdleTimeoutRejectsHeartbeatStallAndDoesNotCache(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":%q}}]}\n\n", strings.Repeat("thinking ", 30))
		w.(http.Flusher).Flush()
		ticker := time.NewTicker(40 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				io.WriteString(w, ": ping\n\n")
				w.(http.Flusher).Flush()
			}
		}
	}))
	defer api.Close()
	p := protocolGateway(t, &config.Upstream{ID: "up", Enabled: true, BaseURL: api.URL, Models: []string{"m"}, APIKeys: []string{"key"}})
	if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.StreamIdleTimeoutSeconds = 1; return nil }); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	w := protocolRequest(p, "openai", `{"model":"m","stream":true,"messages":[]}`)
	if w.Code != 200 || time.Since(started) > 3*time.Second {
		t.Fatal("heartbeat stream was not bounded")
	}
	if len(p.CachedUpstreams()) != 0 || len(historyFiles(t, p)) != 0 {
		t.Fatal("stalled stream was cached as a verified response")
	}
}

func TestActiveThinkingRenewsIdleLimitAndDoneDoesNotWaitForSocketClose(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; i < 5; i++ {
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":%q}}]}\n\n", strings.Repeat("thinking ", 30))
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(350 * time.Millisecond):
			}
		}
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done() // Provider leaves HTTP open after its terminal frame.
	}))
	defer api.Close()
	p := protocolGateway(t, &config.Upstream{ID: "up", Enabled: true, BaseURL: api.URL, Models: []string{"m"}, APIKeys: []string{"key"}})
	if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.StreamIdleTimeoutSeconds = 1; return nil }); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	w := protocolRequest(p, "openai", `{"model":"m","stream":true,"messages":[]}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "OK") || time.Since(started) > 4*time.Second || len(p.CachedUpstreams()) != 1 || len(historyFiles(t, p)) != 1 {
		t.Fatal("useful thinking was cut off or completed SSE waited for socket close")
	}
}
