package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"

	"aisense/internal/config"
)

func TestLiveRoutingRemovesConfirmedInvalidKeyAndUsesTheNext(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "disabled", true: "enabled"}[enabled], func(t *testing.T) {
			var badCalls, goodCalls atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") == "Bearer bad" {
					badCalls.Add(1)
					w.WriteHeader(401)
					io.WriteString(w, `{"error":{"code":"invalid_api_key","message":"Invalid API key"}}`)
					return
				}
				goodCalls.Add(1)
				io.WriteString(w, parallelReply)
			}))
			defer provider.Close()
			up := &config.Upstream{ID: "pool", Enabled: true, AuthMode: "swap", BaseURL: provider.URL, APIKeys: []string{"bad", "good"}, Models: []string{"glm-5.3"}}
			p := protocolGateway(t, up)
			if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.RemoveInvalidKeys = enabled; return nil }); err != nil {
				t.Fatal(err)
			}
			w := exactRequest(p, "openai", parallelBody)
			if w.Code != 200 || badCalls.Load() != 1 || goodCalls.Load() != 1 {
				t.Fatalf("key failover failed: status=%d bad=%d good=%d", w.Code, badCalls.Load(), goodCalls.Load())
			}
			want := []string{"bad", "good"}
			if enabled {
				want = []string{"good"}
			}
			if !reflect.DeepEqual(p.Cfg.Get().Upstreams[0].APIKeys, want) {
				t.Fatal("cleanup setting was not applied")
			}
			if next := exactRequest(p, "openai", parallelBody); next.Code != 200 || badCalls.Load() != 1 {
				t.Fatal("invalid credential was sent again")
			}
		})
	}
}

func TestLiveCleanupRetainsRateLimitedAndRestrictedKeys(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"rate", 429, `{"error":{"message":"Rate limit exceeded"}}`},
		{"quota", 402, `{"error":{"message":"Insufficient balance"}}`},
		{"model", 401, `{"error":{"message":"Invalid API key for model glm-5.3"}}`},
		{"bare-auth", 401, `{"error":{"message":"Unauthorized"}}`},
		{"shared-provider", 401, `{"error":{"message":"Upstream provider returned invalid API key"}}`},
		{"parameter", 400, `{"error":{"code":"invalid_api_key","message":"Unknown parameter: invalid_api_key"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(tc.status); io.WriteString(w, tc.body) }))
			defer provider.Close()
			up := &config.Upstream{ID: "keep", Enabled: true, AuthMode: "swap", BaseURL: provider.URL, APIKeys: []string{"keep"}, Models: []string{"glm-5.3"}}
			p := protocolGateway(t, up)
			if err := p.Cfg.Update(func(c *config.Config) error {
				c.Routing.RemoveInvalidKeys = true
				c.Routing.RequestStartTimeoutSeconds = 1
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			exactRequest(p, "openai", parallelBody)
			if current := p.Cfg.Get().Upstreams[0]; !current.Enabled || !reflect.DeepEqual(current.APIKeys, []string{"keep"}) {
				t.Fatal("a recoverable or ambiguous response deleted a key")
			}
		})
	}
}
