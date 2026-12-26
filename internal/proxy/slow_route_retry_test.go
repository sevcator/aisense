package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"aisense/internal/config"
)

func TestRepeatedStartupTimeoutBackoffIsModelScopedAndSuccessResetsIt(t *testing.T) {
	var stalled atomic.Bool
	stalled.Store(true)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		if stalled.Load() {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, openaiReply)
	}))
	defer api.Close()
	up := &config.Upstream{AuthMode: "none", ID: "slow", Enabled: true, BaseURL: api.URL, Models: []string{"m", "other"}}
	p := protocolGateway(t, up)
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Routing.ResponseStartTimeoutSeconds = 1
		c.Routing.RequestStartTimeoutSeconds = 0
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A sole provider can still be tried as a bounded last resort; each genuine
	// timeout must increase the model's rest rather than renewing a fixed 30s.
	for _, want := range []time.Duration{8 * time.Minute, 30 * time.Minute} {
		w := protocolRequest(p, "openai", `{"model":"m","messages":[{"role":"user","content":"hello"}]}`)
		if w.Code == 200 {
			t.Fatal("stalled provider unexpectedly answered")
		}
		health := p.Health.Snapshot(p.Cfg.Get().Upstreams)[0]
		if len(health.UnavailableModels) != 1 || time.Until(health.UnavailableModels[0].CooldownUntil) < want-3*time.Second {
			t.Fatalf("timeout rest did not escalate to %s: %+v", want, health)
		}
		if p.Health.FailureRank(up, "other") != 0 {
			t.Fatal("model backoff widened to another model or persisted endpoint state")
		}
	}
	stalled.Store(false)
	if w := protocolRequest(p, "openai", `{"model":"m","messages":[{"role":"user","content":"hello"}]}`); w.Code != 200 {
		t.Fatalf("recovered route could not be revalidated: %d", w.Code)
	}
	if p.Health.FailureRank(up, "m") != 0 {
		t.Fatal("successful revalidation did not clear the model rest")
	}
	if rest := p.Health.Penalize(up, "m", "a later independent failure"); rest != 2*time.Minute {
		t.Fatalf("success retained old strikes: %s", rest)
	}
}
