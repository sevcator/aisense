package proxy

import (
	"bytes"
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

const completionTokensError = `{"error":{"message":"Unsupported parameter: 'max_tokens' is not supported with this model. Use 'max_completion_tokens' instead.","type":"invalid_request_error","param":"max_tokens","code":"unsupported_parameter"}}`

func TestCompletionTokensRetryLearnsProviderWithoutChangingAgentHistory(t *testing.T) {
	var calls, legacy atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		var doc map[string]json.RawMessage
		if json.Unmarshal(body, &doc) != nil {
			t.Error("invalid outgoing JSON")
		}
		if !bytes.Contains(doc["messages"], []byte("9007199254740993")) || !bytes.Contains(doc["tools"], []byte("gateway_probe")) || string(doc["reasoning_effort"]) != `"medium"` {
			t.Error("compatibility adaptation changed history, tools or effort")
		}
		w.Header().Set("Content-Type", "application/json")
		if doc["max_tokens"] != nil {
			legacy.Add(1)
			w.WriteHeader(400)
			io.WriteString(w, completionTokensError)
			return
		}
		if string(doc["max_completion_tokens"]) != "512" {
			t.Error("token limit changed")
		}
		io.WriteString(w, okCompletion)
	}))
	defer api.Close()
	up := &config.Upstream{ID: "provider", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: []string{"m"}}
	p := protocolGateway(t, up)
	useMeasuredRouting(t, p)
	body := `{"model":"m","max_tokens":512,"reasoning_effort":"medium","messages":[{"role":"user","content":"hi","task_id":9007199254740993}],"tools":[{"type":"function","function":{"name":"gateway_probe","parameters":{"type":"object"}}}]}`
	for i := 0; i < 2; i++ {
		w := protocolRequest(p, "openai", body)
		if w.Code != 200 {
			t.Fatalf("legacy limit stopped automatic adaptation: %d", w.Code)
		}
	}
	if calls.Load() != 3 || legacy.Load() != 1 || p.Health.FailureRank(up, "m") != 0 {
		t.Fatalf("adaptation repeated a refusal or penalized a working route: calls=%d legacy=%d", calls.Load(), legacy.Load())
	}
	changed := *up
	changed.BaseURL = "https://replacement.invalid"
	if got := p.prepareCompletionTokens(&changed, "openai", []byte(body)); string(got) != body {
		t.Fatal("endpoint edit inherited old parameter requirements")
	}
	if got := p.prepareCompletionTokens(up, "anthropic", []byte(body)); string(got) != body {
		t.Fatal("Anthropic wire payload lost max_tokens")
	}
	other := strings.Replace(body, `"model":"m"`, `"model":"other"`, 1)
	if got := p.prepareCompletionTokens(up, "openai", []byte(other)); string(got) != other {
		t.Fatal("different model inherited parameter requirements")
	}
}

func TestCompletionTokensRetryAfterAnthropicConversion(t *testing.T) {
	var legacy, successful atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			w.WriteHeader(404)
			io.WriteString(w, `{"error":{"message":"not found"}}`)
			return
		}
		var doc map[string]json.RawMessage
		json.NewDecoder(r.Body).Decode(&doc)
		if string(doc["model"]) == "null" {
			w.WriteHeader(400)
			io.WriteString(w, `{"error":{"message":"messages must be an array","type":"invalid_request_error"}}`)
			return
		}
		if doc["max_tokens"] != nil {
			legacy.Add(1)
			w.WriteHeader(400)
			io.WriteString(w, completionTokensError)
			return
		}
		if string(doc["max_completion_tokens"]) != "7" {
			t.Error("converted completion limit changed")
		}
		successful.Add(1)
		io.WriteString(w, openaiReply)
	}))
	defer api.Close()
	p := protocolGateway(t, &config.Upstream{ID: "provider", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: []string{"m"}})
	useMeasuredRouting(t, p)
	for i := 0; i < 2; i++ {
		w := protocolRequest(p, "anthropic", `{"model":"m","max_tokens":7,"messages":[{"role":"user","content":"hi"}]}`)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"type":"message"`) {
			t.Fatalf("converted request did not adapt: status=%d", w.Code)
		}
	}
	if legacy.Load() != 1 || successful.Load() != 2 {
		t.Fatalf("wire format adaptation did not persist: legacy=%d successful=%d", legacy.Load(), successful.Load())
	}
}

func TestCompletionTokensRetrySharesOriginalStartAllowance(t *testing.T) {
	var calls atomic.Int32
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := calls.Add(1)
		io.Copy(io.Discard, r.Body)
		if call == 1 {
			select {
			case <-time.After(700 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
			w.WriteHeader(400)
			io.WriteString(w, completionTokensError)
			return
		}
		select {
		case <-time.After(600 * time.Millisecond):
			io.WriteString(w, okCompletion)
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	var fallbackCalls atomic.Int32
	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fallbackCalls.Add(1); io.WriteString(w, okCompletion) }))
	defer fast.Close()
	p := protocolGateway(t,
		&config.Upstream{ID: "slow", Enabled: true, Priority: 0, AuthMode: "none", BaseURL: slow.URL, Models: []string{"m"}},
		&config.Upstream{ID: "fast", Enabled: true, Priority: 10, AuthMode: "none", BaseURL: fast.URL, Models: []string{"m"}})
	useMeasuredRouting(t, p)
	if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.ResponseStartTimeoutSeconds = 1; return nil }); err != nil {
		t.Fatal(err)
	}
	w := protocolRequest(p, "openai", `{"model":"m","max_tokens":512,"messages":[]}`)
	if w.Code != 200 || calls.Load() != 2 || fallbackCalls.Load() != 1 {
		t.Fatalf("compatibility retry renewed its startup allowance: status=%d slow=%d fallback=%d", w.Code, calls.Load(), fallbackCalls.Load())
	}
}

func TestCompletionTokensRetryRequiresExplicitUncommittedEvidence(t *testing.T) {
	body := []byte(`{"model":"m","max_tokens":3,"messages":[]}`)
	for _, evidence := range []string{
		`{"error":{"message":"max_tokens must be positive"}}`,
		`{"error":{"message":"max_completion_tokens is not supported; use max_tokens instead"}}`,
		`{"error":{"message":"quota exhausted"}}`,
	} {
		if completionTokensRetry(&forwardResult{status: 400, body: []byte(evidence)}, body) {
			t.Fatal("unrelated error caused token adaptation")
		}
	}
	for _, fr := range []*forwardResult{{status: 200}, {status: 400, committed: true}, {status: 400, localFailure: true}} {
		fr.body = []byte(completionTokensError)
		if completionTokensRetry(fr, body) {
			t.Fatal("successful, committed or local response retried")
		}
	}
	fixed, changed := completionTokensBody([]byte(`{"messages":[],"max_tokens":3,"max_completion_tokens":9}`))
	if !changed || !bytes.Contains(fixed, []byte(`"max_completion_tokens":9`)) || bytes.Contains(fixed, []byte(`"max_tokens"`)) {
		t.Fatal("explicit completion token limit was overwritten")
	}
}
