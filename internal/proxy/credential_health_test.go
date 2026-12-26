package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"aisense/internal/config"
)

func TestModelAccessFailureRotatesCredentialsWithoutRestingOtherModels(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		model := modelFromBody(body)
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mu.Lock()
		seen = append(seen, key+"/"+model)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if key == "first" && model == "premium" {
			w.WriteHeader(403)
			io.WriteString(w, `{"error":{"message":"This model requires a paid plan"}}`)
			return
		}
		io.WriteString(w, openaiReply)
	}))
	defer api.Close()
	up := &config.Upstream{ID: "up", BaseURL: api.URL, Enabled: true, AuthMode: "swap", APIKeys: []string{"first", "second"}, Models: []string{"premium", "ordinary"}}
	p := protocolGateway(t, up)
	if w := protocolRequest(p, "openai", `{"model":"premium","messages":[]}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if p.keyReady(up, "first", "premium") {
		t.Fatal("denied model remained ready on this credential")
	}
	if !p.keyReady(up, "first", "ordinary") {
		t.Fatal("model denial rested unrelated models")
	}
	if len(p.Cfg.Get().Upstreams[0].APIKeys) != 2 {
		t.Fatal("credential was removed")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[0] != "first/premium" || seen[1] != "second/premium" {
		t.Fatal(seen)
	}
}

func TestCredentialCooldownBoundsAndIdentitySafeReset(t *testing.T) {
	up := &config.Upstream{ID: "up", BaseURL: "https://old.invalid", Enabled: true, AuthMode: "swap", APIKeys: []string{"key"}, Models: []string{"m"}}
	p := protocolGateway(t, up)
	p.markUpstreamKeyFailure(up, "key", 429, http.Header{"Retry-After": []string{"9223372036854775807"}})
	if until := p.UpstreamKeyCooldowns(up)[0]; time.Until(until) < 23*time.Hour || time.Until(until) > 24*time.Hour {
		t.Fatal("Retry-After overflowed", until)
	}
	p.markUpstreamKeyFailure(up, "key", 429, http.Header{"Retry-After": []string{"1"}})
	if time.Until(p.UpstreamKeyCooldowns(up)[0]) < 23*time.Hour {
		t.Fatal("concurrent failure shortened cooldown")
	}
	if err := p.Cfg.Update(func(c *config.Config) error { c.Upstreams[0].BaseURL = "https://new.invalid"; return nil }); err != nil {
		t.Fatal(err)
	}
	current := p.Cfg.Get().Upstreams[0]
	p.markUpstreamKeyFailure(current, "key", 401, nil)
	p.ResetUpstreamKeys(up)
	if p.keyReady(current, "key", "m") {
		t.Fatal("delayed reset cleared edited identity's cooldown")
	}
	p.ResetUpstreamKeys(current)
	if !p.keyReady(current, "key", "m") {
		t.Fatal("current identity reset did not restore readiness")
	}
}
