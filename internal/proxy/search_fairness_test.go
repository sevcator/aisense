package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aisense/internal/config"
)

func TestColdSearchTriesAnotherEndpointBeforeUnknownKeyPool(t *testing.T) {
	var rejected, working atomic.Int32
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rejected.Add(1)
		w.WriteHeader(401)
		io.WriteString(w, `{"error":{"message":"invalid API key"}}`)
	}))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		working.Add(1)
		io.WriteString(w, openaiReply)
	}))
	defer good.Close()
	p := protocolGateway(t,
		&config.Upstream{ID: "pool", Enabled: true, Priority: 1, AuthMode: "swap", BaseURL: bad.URL, Models: []string{"glm-5.3"}, APIKeys: []string{"a", "b", "c", "d", "e"}},
		&config.Upstream{ID: "working", Enabled: true, Priority: 2, AuthMode: "none", BaseURL: good.URL, Models: []string{"glm-5.3"}})
	w := exactRequest(p, "openai", `{"model":"glm-5.3","messages":[]}`)
	if w.Code != 200 || rejected.Load() != 1 || working.Load() != 1 {
		t.Fatalf("unknown keys monopolized cold search: status=%d rejected=%d working=%d", w.Code, rejected.Load(), working.Load())
	}
}

func TestMeasuredEndpointWithoutKeyProofGetsOneKeyBeforeOtherEndpoints(t *testing.T) {
	for _, fallbackWorks := range []bool{true, false} {
		t.Run(map[bool]string{true: "another-endpoint", false: "later-key-still-recovers"}[fallbackWorks], func(t *testing.T) {
			var calls atomic.Int32
			pool := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if !fallbackWorks && r.Header.Get("Authorization") == "Bearer later-working" {
					io.WriteString(w, openaiReply)
					return
				}
				w.WriteHeader(503)
				io.WriteString(w, `{"error":{"message":"temporarily unavailable"}}`)
			}))
			defer pool.Close()
			fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if fallbackWorks {
					io.WriteString(w, openaiReply)
					return
				}
				w.WriteHeader(404)
				io.WriteString(w, `{"error":{"message":"model not found"}}`)
			}))
			defer fallback.Close()
			up := &config.Upstream{ID: "measured", Enabled: true, Priority: 1, AuthMode: "swap", BaseURL: pool.URL, Models: []string{"m"}, APIKeys: []string{"first", "later-working", "third"}}
			p := protocolGateway(t, up, &config.Upstream{ID: "alternative", Enabled: true, Priority: 2, AuthMode: "none", BaseURL: fallback.URL, Models: []string{"m"}})
			p.Health.RecordLatency(up, "m", 10*time.Millisecond)
			w := exactRequest(p, "openai", `{"model":"m","messages":[]}`)
			want := int32(1)
			if !fallbackWorks {
				want = 2
			}
			if w.Code != 200 || calls.Load() != want {
				t.Fatalf("unidentified measured credentials monopolized search or got lost: status=%d pool_calls=%d want=%d", w.Code, calls.Load(), want)
			}
		})
	}
}

func TestExplicitModelRetirementIsNotRetriedWithEveryKey(t *testing.T) {
	var retired, ordinary atomic.Int32
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if modelOf(r) == "ordinary" {
			ordinary.Add(1)
			io.WriteString(w, openaiReply)
			return
		}
		retired.Add(1)
		w.WriteHeader(410)
		io.WriteString(w, `{"detail":"The model glm-5.3 has reached its end of life and is no longer available."}`)
	}))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, openaiReply)
	}))
	defer good.Close()
	up := &config.Upstream{ID: "retired", Enabled: true, Priority: 1, AuthMode: "swap", BaseURL: bad.URL, Models: []string{"glm-5.3", "ordinary"}, APIKeys: []string{"a", "b", "c", "d"}}
	p := protocolGateway(t, up, &config.Upstream{ID: "working", Enabled: true, Priority: 2, AuthMode: "none", BaseURL: good.URL, Models: []string{"glm-5.3"}})
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	for range 2 {
		fr, err := p.forwardOnce(up, "openai", "/v1", r, []byte(`{"model":"glm-5.3","messages":[]}`), nil, httptest.NewRecorder())
		if err != nil || fr == nil {
			t.Fatalf("retirement request failed unexpectedly: %v", err)
		}
	}
	w := exactRequest(p, "openai", `{"model":"ordinary","messages":[]}`)
	if retired.Load() != 1 || w.Code != 200 || ordinary.Load() != 1 || len(p.Cfg.Get().Upstreams[0].APIKeys) != 4 {
		t.Fatalf("a retired model consumed keys or blocked another model: retired=%d status=%d ordinary=%d", retired.Load(), w.Code, ordinary.Load())
	}
	if p.rawRouteReady(up, "glm-5.3") || !p.rawRouteReady(up, "ordinary") {
		t.Fatal("retirement was not scoped to this endpoint/model")
	}
}

func TestColdSearchEventuallyTriesLaterKeysWithoutRepeatingOne(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mu.Lock()
		calls = append(calls, key)
		mu.Unlock()
		if key == "working" {
			io.WriteString(w, openaiReply)
			return
		}
		w.WriteHeader(503)
		io.WriteString(w, `{"error":{"message":"server temporarily unavailable"}}`)
	}))
	defer a.Close()
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		io.WriteString(w, `{"error":{"message":"model not found"}}`)
	}))
	defer b.Close()
	p := protocolGateway(t,
		&config.Upstream{ID: "pool", Enabled: true, Priority: 1, AuthMode: "swap", BaseURL: a.URL, Models: []string{"m"}, APIKeys: []string{"first", "second", "working"}},
		&config.Upstream{ID: "missing", Enabled: true, Priority: 2, AuthMode: "none", BaseURL: b.URL, Models: []string{"m"}})
	w := exactRequest(p, "openai", `{"model":"m","messages":[]}`)
	mu.Lock()
	defer mu.Unlock()
	if w.Code != 200 || len(calls) != 3 || calls[2] != "working" {
		t.Fatalf("endpoint rounds lost or repeated a credential: status=%d keys=%v", w.Code, calls)
	}
}

func TestEndpointRoundsExcludeOtherEndpointsFromProviderBudget(t *testing.T) {
	var working, fallback atomic.Int32
	pool := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		select {
		case <-time.After(350 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		if r.Header.Get("Authorization") == "Bearer first" {
			w.WriteHeader(503)
			io.WriteString(w, `{"error":{"message":"server unavailable"}}`)
		} else {
			working.Add(1)
			io.WriteString(w, openaiReply)
		}
	}))
	defer pool.Close()
	missing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		select {
		case <-time.After(700 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(404)
		io.WriteString(w, `{"error":{"message":"model not found"}}`)
	}))
	defer missing.Close()
	last := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallback.Add(1)
		w.WriteHeader(404)
		io.WriteString(w, `{"error":{"message":"model not found"}}`)
	}))
	defer last.Close()
	p := protocolGateway(t,
		&config.Upstream{ID: "pool", Enabled: true, Priority: 1, AuthMode: "swap", BaseURL: pool.URL, Models: []string{"m"}, APIKeys: []string{"first", "working"}},
		&config.Upstream{ID: "missing", Enabled: true, Priority: 2, AuthMode: "none", BaseURL: missing.URL, Models: []string{"m"}},
		&config.Upstream{ID: "last", Enabled: true, Priority: 3, AuthMode: "none", BaseURL: last.URL, Models: []string{"m"}})
	if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.ResponseStartTimeoutSeconds = 1; return nil }); err != nil {
		t.Fatal(err)
	}
	w := exactRequest(p, "openai", `{"model":"m","messages":[]}`)
	if w.Code != 200 || working.Load() != 1 || fallback.Load() != 1 {
		t.Fatalf("another endpoint consumed this provider's startup budget: status=%d working=%d last=%d", w.Code, working.Load(), fallback.Load())
	}
}

func TestRetirementEvidenceRejectsAccountAndParameterErrors(t *testing.T) {
	for _, tc := range []struct {
		status  int
		text    string
		retired bool
	}{
		{410, "The model has reached its end of life and is no longer available", true},
		{410, "The model has been retired", true},
		{403, "The model has reached its end of life", false},
		{410, "This model requires a paid plan and is no longer available", false},
		{410, "Your account is no longer available for this model", false},
		{410, "Unknown parameter: model has reached its end of life", false},
		{410, "The model is temporarily unavailable", false},
	} {
		fr := rateFailure(tc.status, `{"error":{"message":"`+tc.text+`"}}`, "")
		if retiredModel(fr) != tc.retired {
			t.Fatalf("wrong retirement classification for status=%d message=%q", tc.status, tc.text)
		}
	}
}

func TestColdModelUsesWorkingAccountWithoutBorrowingOtherModelLatency(t *testing.T) {
	var unknownCalls atomic.Int32
	unknown := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		unknownCalls.Add(1)
		w.WriteHeader(401)
		io.WriteString(w, `{"error":{"message":"invalid API key"}}`)
	}))
	defer unknown.Close()
	var selected atomic.Value
	known := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		selected.Store(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		if modelOf(r) != "glm-5.3" {
			t.Error("working-account history substituted another model")
		}
		io.WriteString(w, openaiReply)
	}))
	defer known.Close()
	a := &config.Upstream{ID: "unknown", Enabled: true, Priority: 1, AuthMode: "swap", BaseURL: unknown.URL, Models: []string{"glm-5.3"}, APIKeys: []string{"unproven"}}
	b := &config.Upstream{ID: "account-proof", Enabled: true, Priority: 2, AuthMode: "swap", BaseURL: known.URL, Models: []string{"glm-5.3", "glm-5.3-flash"}, APIKeys: []string{"unknown", "working"}}
	p := protocolGateway(t, a, b)
	p.setCachedUpstream("openai", "glm-5.3-flash", b, "working", "glm-5.3-flash")
	p.Health.RecordLatency(b, "glm-5.3-flash", time.Millisecond)
	w := exactRequest(p, "openai", `{"model":"glm-5.3","messages":[]}`)
	if w.Code != 200 || selected.Load() != "working" || unknownCalls.Load() != 0 {
		t.Fatalf("cold search ignored a recently working account: status=%d selected=%v unknown=%d", w.Code, selected.Load(), unknownCalls.Load())
	}
	if timing := p.Health.StartTiming(b, "glm-5.3"); timing.Samples != 1 {
		t.Fatal("another model's latency trained this model")
	}
	// A real measurement for the requested model must remain stronger than
	// an account hint, even if that account answered another model faster.
	fresh := protocolGateway(t, a, b)
	fresh.setCachedUpstream("openai", "glm-5.3-flash", b, "working", "glm-5.3-flash")
	fresh.Health.RecordLatency(b, "glm-5.3-flash", time.Millisecond)
	fresh.Health.RecordLatency(a, "glm-5.3", time.Second)
	if order := fresh.candidates("openai", "glm-5.3", true, nil); order[0].ID != a.ID {
		t.Fatal("an account hint overrode actual per-model startup evidence")
	}
}

func TestEndpointRoundsDoNotInventAliasRetriesAfterServerFailure(t *testing.T) {
	const model = "glm-5.3-flash"
	var calls, aliases atomic.Int32
	failed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if modelOf(r) != model {
			aliases.Add(1)
		}
		w.WriteHeader(503)
		io.WriteString(w, `{"error":{"message":"server temporarily unavailable"}}`)
	}))
	defer failed.Close()
	up := &config.Upstream{ID: "pool", Enabled: true, AuthMode: "swap", BaseURL: failed.URL, Models: []string{model}, APIKeys: []string{"proven", "other"}}
	p := protocolGateway(t, up)
	p.setCachedUpstream("openai", model, up, "proven", model)
	if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.RequestStartTimeoutSeconds = 0; return nil }); err != nil {
		t.Fatal(err)
	}
	w := exactRequest(p, "openai", `{"model":"glm-5.3-flash","messages":[]}`)
	if w.Code != 503 || calls.Load() != 2*fallbackRoutingCycles || aliases.Load() != 0 {
		t.Fatalf("an endpoint round retried server failures under another spelling: status=%d calls=%d aliases=%d", w.Code, calls.Load(), aliases.Load())
	}
}

func TestEndpointRoundsAllowAliasOnlyForCredentialThatRefusedItsName(t *testing.T) {
	const model = "glm-5.3-flash"
	var aliasCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := modelOf(r)
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if raw != model {
			aliasCalls.Add(1)
			if key != "spelling" {
				t.Error("a key with a server failure retried a speculative alias")
			}
			io.WriteString(w, openaiReply)
			return
		}
		if key == "temporary" {
			w.WriteHeader(503)
			io.WriteString(w, `{"error":{"message":"server unavailable"}}`)
		} else {
			w.WriteHeader(404)
			io.WriteString(w, `{"error":{"message":"model not found"}}`)
		}
	}))
	defer upstream.Close()
	p := protocolGateway(t, &config.Upstream{ID: "pool", Enabled: true, AuthMode: "swap", BaseURL: upstream.URL, Models: []string{model}, APIKeys: []string{"temporary", "spelling"}})
	w := exactRequest(p, "openai", `{"model":"glm-5.3-flash","messages":[]}`)
	if w.Code != 200 || aliasCalls.Load() != 1 {
		t.Fatalf("a real model-name refusal lost its alias retry: status=%d aliases=%d", w.Code, aliasCalls.Load())
	}
}
