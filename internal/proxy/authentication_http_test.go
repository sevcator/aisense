package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aisense/internal/config"
)

// A ResponseRecorder is not an http.Hijacker and hid this production-only bug:
// rejected credentials closed the connection without any HTTP response.
func TestInvalidGatewayCredentialsAlwaysReturnHTTPError(t *testing.T) {
	for _, typ := range []string{"openai", "anthropic"} {
		t.Run(typ, func(t *testing.T) {
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(500) }))
			defer upstream.Close()
			p := protocolGateway(t, &config.Upstream{ID: "not-contacted", Enabled: true, BaseURL: upstream.URL, Models: []string{"m"}, APIKeys: []string{"provider-key"}})
			if err := p.Cfg.Update(func(c *config.Config) error {
				c.APIKeys = append(c.APIKeys,
					&config.APIKey{ID: "disabled", Key: "disabled-key", Enabled: false},
					&config.APIKey{ID: "mgmt", Key: "aisense_mgmt_proxy_rejected", Type: config.APIKeyTypeManagement, Enabled: true},
				)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if typ == "openai" {
					p.ServeOpenAI(w, r)
				} else {
					p.ServeAnthropic(w, r)
				}
			}))
			defer gateway.Close()
			client := &http.Client{Timeout: 2 * time.Second}
			for _, creds := range []struct{ name, authorization, apiKey string }{{name: "missing"}, {name: "invalid", authorization: "Bearer rejected-key"}, {name: "disabled", authorization: "Bearer disabled-key"}, {name: "management key", authorization: "Bearer aisense_mgmt_proxy_rejected"}, {name: "invalid x-api-key", apiKey: "rejected-key"}} {
				for _, path := range []string{"/", "/v1/models", "/v1/chat/completions"} {
					method, body := http.MethodGet, ""
					if path == "/v1/chat/completions" {
						method = http.MethodPost
						body = `{"model":"m","stream":true,"messages":[]}`
					}
					r, _ := http.NewRequest(method, gateway.URL+path, strings.NewReader(body))
					r.Header.Set("Content-Type", "application/json")
					if creds.authorization != "" {
						r.Header.Set("Authorization", creds.authorization)
					}
					if creds.apiKey != "" {
						r.Header.Set("x-api-key", creds.apiKey)
					}
					resp, err := client.Do(r)
					if err != nil {
						t.Errorf("%s %s: rejected auth returned no response: %v", creds.name, path, err)
						continue
					}
					data, readErr := io.ReadAll(resp.Body)
					resp.Body.Close()
					var envelope struct {
						Type  string `json:"type"`
						Error struct {
							Type string `json:"type"`
						} `json:"error"`
					}
					if readErr != nil || resp.StatusCode != 401 || json.Unmarshal(data, &envelope) != nil || envelope.Error.Type != "authentication_error" {
						t.Errorf("%s %s: invalid HTTP auth error status=%d read=%v", creds.name, path, resp.StatusCode, readErr)
					}
					if typ == "anthropic" && envelope.Type != "error" {
						t.Error("Anthropic error envelope was not preserved")
					}
					if strings.Contains(string(data), "rejected-key") || strings.Contains(string(data), "disabled-key") || strings.Contains(string(data), "provider-key") {
						t.Error("auth error exposed credentials")
					}
				}
			}
			valid, _ := http.NewRequest(http.MethodGet, gateway.URL+"/v1/models", nil)
			valid.Header.Set("Authorization", "Bearer client-key")
			resp, err := client.Do(valid)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != 200 {
				t.Fatalf("valid key rejected: %d", resp.StatusCode)
			}
			if calls.Load() != 0 {
				t.Fatalf("unauthenticated requests reached a provider: %d", calls.Load())
			}
		})
	}
}
