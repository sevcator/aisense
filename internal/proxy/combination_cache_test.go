package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"aisense/internal/config"
)

func TestSuccessfulCombinationsKeepOlderReadyKeyAndExactModelAfterRestart(t *testing.T) {
	var good, wrong atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		if r.Header.Get("Authorization") != "Bearer older-working" || body.Model != "working/gpt-5.5" {
			wrong.Add(1)
			w.WriteHeader(503)
			return
		}
		good.Add(1)
		io.WriteString(w, okCompletion)
	}))
	defer api.Close()
	up := &config.Upstream{ID: "up", Enabled: true, AuthMode: "swap", BaseURL: api.URL, Models: []string{"gpt-5.5"}, ModelAliases: map[string][]string{"gpt-5.5": {"broken/gpt-5.5", "working/gpt-5.5"}}, APIKeys: []string{"never-worked", "older-working", "newer-working"}}
	p := protocolGateway(t, up)
	useMeasuredRouting(t, p)
	p.setCachedUpstream("openai", "gpt-5.5", up, "older-working", "working/gpt-5.5")
	p.setCachedUpstream("openai", "gpt-5.5", up, "newer-working", "working/gpt-5.5")
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Upstreams[0].KeyBlockedModels = map[string][]string{config.KeyFingerprint("newer-working"): {"working/gpt-5.5"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(p.Cfg.Path())
	if err != nil {
		t.Fatal(err)
	}
	fresh := New(loaded, p.Store)
	t.Cleanup(fresh.CloseTestConnections)
	if got := fresh.CachedUpstreams(); len(got) != 1 || got[0].KeyFingerprint != config.KeyFingerprint("older-working") {
		t.Fatalf("dashboard included a blocked credential: %v", got)
	}
	if got := fresh.successfulRouteEntries("openai", "gpt-5.5"); len(got) != 2 {
		t.Fatalf("historical combinations overwritten: %d", len(got))
	}
	w := protocolRequest(fresh, "openai", `{"model":"gpt-5.5","messages":[]}`)
	if w.Code != 200 || good.Load() != 1 || wrong.Load() != 0 {
		t.Fatalf("ready proven combination was not first: status=%d good=%d wrong=%d", w.Code, good.Load(), wrong.Load())
	}
}

func TestInvalidAnswerForOneCredentialPreservesOtherSuccessfulCombinations(t *testing.T) {
	up := &config.Upstream{ID: "up", Enabled: true, AuthMode: "swap", BaseURL: "https://example.invalid", Models: []string{"m"}, APIKeys: []string{"a", "b"}}
	p := protocolGateway(t, up)
	p.setCachedUpstream("openai", "m", up, "a", "m")
	p.setCachedUpstream("openai", "m", up, "b", "m")
	if err := p.invalidateSuccessfulRoute(up, "openai", "m", time.Now(), config.KeyFingerprint("a")); err != nil {
		t.Fatal(err)
	}
	got := p.CachedUpstreams()
	if len(got) != 1 || got[0].KeyFingerprint != config.KeyFingerprint("b") {
		t.Fatal("one bad credential erased a different working credential")
	}
}
