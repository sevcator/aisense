package proxy

import (
	"aisense/internal/config"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestForwardingPersistsInferenceHealth(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		disabled bool
		want     string
	}{
		{"success", 200, openaiReply, false, "available"},
		{"disabled-success", 200, openaiReply, true, "available"},
		{"temporary-rate-limit", 429, `{"error":{"message":"rate limit"}}`, false, ""},
		{"quota-failure", 429, `{"error":{"message":"insufficient account balance"}}`, false, "unavailable"},
		{"validation", 400, `{"error":{"message":"Unknown field invalid_api_key"}}`, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.body))
			}))
			defer s.Close()
			p := credentialProxy(t, s.URL, []string{"a"})
			if err := p.Cfg.Update(func(c *config.Config) error {
				c.Routing.RequestStartTimeoutSeconds = 0
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			credentialRequest(p)
			got := p.Cfg.Get().Upstreams[0].Health
			if tc.want == "" {
				if got != nil {
					t.Fatalf("non-inference validation saved health: %+v", got)
				}
				return
			}
			if got == nil || got.Status != tc.want {
				t.Fatalf("saved health=%+v want=%s", got, tc.want)
			}
		})
	}
}
