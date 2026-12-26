package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"aisense/internal/config"
)

// Credential failures wrapped in a generic request-error type have already
// been recognized by policy. They must not spend two extra capability probes
// per key before letting another credential or upstream answer.
func TestRecognizedAccountErrorsSkipProtocolProbes(t *testing.T) {
	for _, typ := range []string{"openai", "anthropic"} {
		for _, status := range []int{401, 402, 403, 429} {
			t.Run(fmt.Sprintf("%s/%d", typ, status), func(t *testing.T) {
				var failedCalls, probeCalls, goodCalls atomic.Int32
				failed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					failedCalls.Add(1)
					var body map[string]any
					_ = json.NewDecoder(r.Body).Decode(&body)
					if body["model"] == nil {
						probeCalls.Add(1)
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(status)
					io.WriteString(w, `{"error":{"type":"invalid_request_error","message":"Account access denied"}}`)
				}))
				defer failed.Close()
				payload := `{"model":"m","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"inspect","parameters":{"type":"object"}}}],"provider_extension":{"keep":true}}`
				reply := openaiReply
				if typ == "anthropic" {
					payload = `{"model":"m","max_tokens":20,"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"inspect","input_schema":{"type":"object"}}],"provider_extension":{"keep":true}}`
					reply = anthropicReply
				}
				good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					goodCalls.Add(1)
					body, _ := io.ReadAll(r.Body)
					if !bytes.Contains(body, []byte(`"tools"`)) || !bytes.Contains(body, []byte(`"provider_extension"`)) {
						t.Error("failover dropped native request fields")
					}
					w.Header().Set("Content-Type", "application/json")
					io.WriteString(w, reply)
				}))
				defer good.Close()
				p := protocolGateway(t,
					&config.Upstream{ID: "failed", Priority: 1, Enabled: true, Type: typ, BaseURL: failed.URL + "/v1", Models: []string{"m"}, APIKeys: []string{"one", "two", "three"}},
					&config.Upstream{ID: "good", Priority: 2, Enabled: true, Type: typ, BaseURL: good.URL + "/v1", Models: []string{"m"}, APIKeys: []string{"working"}},
				)
				w := protocolRequest(p, typ, payload)
				if w.Code != http.StatusOK || w.Body.String() != reply || goodCalls.Load() != 1 {
					t.Fatalf("failover: status=%d good calls=%d", w.Code, goodCalls.Load())
				}
				// A cold endpoint gets one account attempt before the next
				// endpoint; a working alternative avoids the remaining pool.
				if failedCalls.Load() != 1 || probeCalls.Load() != 0 {
					t.Fatalf("recognized account error wasted probes: calls=%d probes=%d", failedCalls.Load(), probeCalls.Load())
				}
				for _, up := range p.Cfg.Get().Upstreams {
					if up.ID == "failed" && len(up.APIKeys) != 3 {
						t.Fatal("ambiguous account evidence deleted a credential")
					}
				}
			})
		}
	}
}

// A bare 401 can still be a wrong native endpoint/auth-header format. Retain
// discovery where there is no structured request/account error evidence.
func TestBareNativeAuthStatusStillAllowsProtocolDiscovery(t *testing.T) {
	var probes, real atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, "Unauthorized")
			return
		}
		if r.Header.Get("X-Api-Key") != "up-key" {
			t.Error("alternate operation did not receive native auth headers")
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["model"] == nil {
			probes.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":{"message":"messages must be an array"}}`)
			return
		}
		real.Add(1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, anthropicReply)
	}))
	defer api.Close()
	p := protocolGateway(t, &config.Upstream{ID: "up", Enabled: true, BaseURL: api.URL + "/v1", Models: []string{"m"}, APIKeys: []string{"up-key"}})
	w := protocolRequest(p, "openai", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "hello") || real.Load() != 1 || probes.Load() != 1 {
		t.Fatalf("bare auth status lost protocol fallback: status=%d real=%d probes=%d", w.Code, real.Load(), probes.Load())
	}
}
