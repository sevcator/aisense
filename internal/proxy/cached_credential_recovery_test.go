package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"aisense/internal/config"
)

func TestKnownFirstReusesSuccessfulCredentialAcrossRestart(t *testing.T) {
	var good, other atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer working" {
			other.Add(1)
			w.WriteHeader(402)
			io.WriteString(w, `{"error":{"message":"quota exhausted"}}`)
			return
		}
		good.Add(1)
		io.WriteString(w, okCompletion)
	}))
	defer api.Close()
	up := &config.Upstream{ID: "cached", Enabled: true, AuthMode: "swap", BaseURL: api.URL, Models: []string{"m"}, APIKeys: []string{"empty-account", "working", "another-empty-account"}}
	p := protocolGateway(t, up)
	useMeasuredRouting(t, p)
	p.setCachedUpstream("openai", "m", up, "working")
	reloaded, err := config.Load(p.Cfg.Path())
	if err != nil {
		t.Fatal(err)
	}
	fresh := New(reloaded, p.Store)
	t.Cleanup(fresh.CloseTestConnections)
	for i := 0; i < 5; i++ {
		w := protocolRequest(fresh, "openai", `{"model":"m","messages":[]}`)
		if w.Code != 200 {
			t.Fatalf("cached credential request failed: %d", w.Code)
		}
	}
	if good.Load() != 5 || other.Load() != 0 {
		t.Fatalf("cached provider still rotated into spent credentials: good=%d other=%d", good.Load(), other.Load())
	}
}

func TestCachedCredentialPreferenceCannotBypassRestrictions(t *testing.T) {
	for _, restriction := range []string{"deleted", "blocked", "cooling", "edited", "wrong-protocol"} {
		t.Run(restriction, func(t *testing.T) {
			var used string
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				used = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
				io.WriteString(w, okCompletion)
			}))
			defer api.Close()
			up := &config.Upstream{ID: "cached", Enabled: true, AuthMode: "swap", BaseURL: api.URL, Models: []string{"m"}, APIKeys: []string{"other", "working"}}
			p := protocolGateway(t, up)
			useMeasuredRouting(t, p)
			typ := "openai"
			if restriction == "wrong-protocol" {
				typ = "anthropic"
			}
			p.setCachedUpstream(typ, "m", up, "working")
			if err := p.Cfg.Update(func(c *config.Config) error {
				switch restriction {
				case "deleted":
					c.Upstreams[0].APIKeys = []string{"other"}
				case "blocked":
					c.Upstreams[0].KeyBlockedModels = map[string][]string{config.KeyFingerprint("working"): {"m"}}
				case "edited":
					c.Upstreams[0].BaseURL += "/edited"
				case "measured-first":

				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if restriction == "cooling" {
				p.markUpstreamKeyFailure(p.Cfg.Get().Upstreams[0], "working", 401, nil)
			}
			if w := protocolRequest(p, "openai", `{"model":"m","messages":[]}`); w.Code != 200 || used != "other" {
				t.Fatalf("cached key bypassed %s: status=%d used=%s", restriction, w.Code, used)
			}
		})
	}
}
