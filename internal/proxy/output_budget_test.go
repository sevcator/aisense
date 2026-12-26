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

const affordableQuote = `{"error":{"message":"This request requires more credits, or fewer max_tokens. You requested up to 131072 tokens, but can only afford 16862."}}`

func TestImplicitOutputBudgetRecoversActualClientOmittedCap(t *testing.T) {
	var calls, quotes atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var doc map[string]json.RawMessage
		json.NewDecoder(r.Body).Decode(&doc)
		if !bytes.Contains(doc["messages"], []byte("9007199254740993")) || !bytes.Contains(doc["tools"], []byte("gateway_probe")) || string(doc["reasoning_effort"]) != `"medium"` {
			t.Error("history, tools, effort or integer precision changed")
		}
		if doc["max_tokens"] == nil {
			quotes.Add(1)
			w.WriteHeader(402)
			io.WriteString(w, affordableQuote)
			return
		}
		if string(doc["max_tokens"]) != "15175" {
			t.Error("quoted output budget was not used")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, openaiStream)
	}))
	defer api.Close()
	up := &config.Upstream{ID: "working", Enabled: true, AuthMode: "swap", APIKeys: []string{"key"}, BaseURL: api.URL, Models: []string{"m"}}
	p := protocolGateway(t, up)
	useMeasuredRouting(t, p)
	body := `{"model":"m","stream":true,"stream_options":{"include_usage":true},"reasoning_effort":"medium","tools":[{"type":"function","function":{"name":"gateway_probe","parameters":{"type":"object"}}}],"messages":[{"role":"user","content":"hello","task_id":9007199254740993}]}`
	for i := 0; i < 2; i++ {
		w := protocolRequest(p, "openai", body)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "[DONE]") {
			t.Fatalf("omitted cap still failed: status=%d", w.Code)
		}
	}
	if calls.Load() != 3 || quotes.Load() != 1 {
		t.Fatalf("affordable key was penalized or quote was not reused: calls=%d quotes=%d", calls.Load(), quotes.Load())
	}
}

func TestImplicitBudgetAndCompletionParameterRetriesCompose(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var doc map[string]json.RawMessage
		json.NewDecoder(r.Body).Decode(&doc)
		if doc["max_tokens"] == nil && doc["max_completion_tokens"] == nil {
			w.WriteHeader(402)
			io.WriteString(w, affordableQuote)
			return
		}
		if doc["max_tokens"] != nil {
			w.WriteHeader(400)
			io.WriteString(w, completionTokensError)
			return
		}
		if string(doc["max_completion_tokens"]) != "15175" {
			t.Error("learned token limit changed")
		}
		io.WriteString(w, okCompletion)
	}))
	defer api.Close()
	p := protocolGateway(t, &config.Upstream{ID: "working", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: []string{"m"}})
	for i := 0; i < 2; i++ {
		if w := protocolRequest(p, "openai", `{"model":"m","messages":[]}`); w.Code != 200 {
			t.Fatalf("combined adaptations failed: %d", w.Code)
		}
	}
	if calls.Load() != 4 {
		t.Fatalf("expected quote/format retries then direct reuse; calls=%d", calls.Load())
	}
}

func TestImplicitOutputBudgetRequiresSpecificQuoteAndPreservesExplicitCaps(t *testing.T) {
	for _, field := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
		body := []byte(`{"model":"m","messages":[],"` + field + `":65536}`)
		if _, _, ok := implicitOutputBudgetRetry(&forwardResult{status: 402, body: []byte(affordableQuote)}, body); ok {
			t.Fatalf("explicit %s changed", field)
		}
	}
	body := []byte(`{"model":"m","messages":[]}`)
	for _, fr := range []*forwardResult{
		{status: 402, committed: true, body: []byte(affordableQuote)},
		{status: 402, localFailure: true, body: []byte(affordableQuote)},
		{status: 200, body: []byte(affordableQuote)},
		{status: 402, body: []byte(`{"error":{"message":"Insufficient credits. This account never purchased credits."}}`)},
		{status: 402, body: []byte(strings.Replace(affordableQuote, "16862", "0", 1))},
		{status: 402, body: []byte(strings.Replace(affordableQuote, "16862", "255", 1))},
		{status: 402, body: []byte(strings.Replace(affordableQuote, "16862", "99999999999999999999", 1))},
	} {
		if _, _, ok := implicitOutputBudgetRetry(fr, body); ok {
			t.Fatal("unrelated or unaffordable response retried")
		}
	}
	fr := &forwardResult{status: 402, body: []byte(strings.Replace(affordableQuote, "16862", "1,000", 1))}
	if limit, available, ok := implicitOutputBudgetRetry(fr, body); !ok || limit != 900 || available != 1000 {
		t.Fatalf("bounded quote parse: limit=%d available=%d ok=%t", limit, available, ok)
	}
}

func TestImplicitOutputBudgetIsCredentialModelAndIdentityScoped(t *testing.T) {
	p := protocolGateway(t)
	up := &config.Upstream{ID: "up", AuthMode: "swap", BaseURL: "https://up.invalid"}
	body := []byte(`{"model":"m","messages":[]}`)
	lookup := budgetKey(up, "m", "key")
	p.implicitOutputBudgets.Store(lookup, outputBudget{limit: 8192, expires: time.Now().Add(time.Minute)})
	if got := p.prepareImplicitOutputBudget(up, "openai", body, "key"); !bytes.Contains(got, []byte(`"max_tokens":8192`)) {
		t.Fatal("known quote was not applied")
	}
	changed := *up
	changed.BaseURL = "https://replacement.invalid"
	passthrough := *up
	passthrough.AuthMode = "passthrough"
	for _, test := range []struct {
		up       *config.Upstream
		typ, key string
		body     []byte
	}{
		{up, "openai", "other", body},
		{&changed, "openai", "key", body},
		{&passthrough, "openai", "key", body},
		{up, "anthropic", "key", body},
		{up, "openai", "key", []byte(`{"model":"other","messages":[]}`)},
		{up, "openai", "key", []byte(`{"model":"m","messages":[],"max_tokens":65536}`)},
	} {
		if got := p.prepareImplicitOutputBudget(test.up, test.typ, test.body, test.key); !bytes.Equal(got, test.body) {
			t.Fatal("budget crossed a scope or caller limit")
		}
	}
	p.implicitOutputBudgets.Store(lookup, outputBudget{limit: 8192, expires: time.Now().Add(-time.Second)})
	if got := p.prepareImplicitOutputBudget(up, "openai", body, "key"); !bytes.Equal(got, body) {
		t.Fatal("expired quote was reused")
	}
}

func TestImplicitOutputBudgetRetrySharesOriginalStartupAllowance(t *testing.T) {
	var slowCalls, fastCalls atomic.Int32
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := slowCalls.Add(1)
		io.Copy(io.Discard, r.Body)
		delay := 700 * time.Millisecond
		if call > 1 {
			delay = 600 * time.Millisecond
		}
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
		if call == 1 {
			w.WriteHeader(402)
			io.WriteString(w, affordableQuote)
			return
		}
		io.WriteString(w, okCompletion)
	}))
	defer slow.Close()
	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fastCalls.Add(1); io.WriteString(w, okCompletion) }))
	defer fast.Close()
	p := protocolGateway(t, &config.Upstream{ID: "slow", Enabled: true, Priority: 0, AuthMode: "none", BaseURL: slow.URL, Models: []string{"m"}}, &config.Upstream{ID: "fast", Enabled: true, Priority: 10, AuthMode: "none", BaseURL: fast.URL, Models: []string{"m"}})
	useMeasuredRouting(t, p)
	if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.ResponseStartTimeoutSeconds = 1; return nil }); err != nil {
		t.Fatal(err)
	}
	w := protocolRequest(p, "openai", `{"model":"m","messages":[]}`)
	if w.Code != 200 || slowCalls.Load() != 2 || fastCalls.Load() != 1 {
		t.Fatalf("budget retry renewed the allowance: status=%d slow=%d fast=%d", w.Code, slowCalls.Load(), fastCalls.Load())
	}
}
