package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aisense/internal/config"
	"aisense/internal/routehealth"
)

func TestRetryCyclesPreferMeasuredKeysAndRecoverOldestFailures(t *testing.T) {
	const model = "deepseek-v4-flash"
	var mu sync.Mutex
	var calls []string
	seen := map[string]int{}
	provider := func(id string, keys []string, priority int) *config.Upstream {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct{ Model string }
			json.NewDecoder(r.Body).Decode(&body)
			if body.Model == "" {
				w.WriteHeader(400)
				io.WriteString(w, `{"error":{"message":"model is required"}}`)
				return
			}
			key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			mu.Lock()
			calls = append(calls, id+"/"+key)
			seen[id+"/"+key]++
			count := seen[id+"/"+key]
			mu.Unlock()
			if id == "known" && key == "unused" && count == 2 {
				io.WriteString(w, openaiReply)
				return
			}
			w.WriteHeader(503)
			io.WriteString(w, `{"error":{"message":"server temporarily unavailable"}}`)
		}))
		t.Cleanup(server.Close)
		return &config.Upstream{ID: id, Enabled: true, AuthMode: "swap", BaseURL: server.URL, Models: []string{model}, APIKeys: keys, Priority: priority}
	}
	known := provider("known", []string{"unused", "proven"}, 100)
	unknown := provider("unknown", []string{"new"}, 0)
	dead := provider("dead", []string{"failed"}, -100)
	p := protocolGateway(t, dead, unknown, known)
	p.setCachedUpstream("openai", model, known, "proven", model)
	p.Health.MarkFailure(dead, model, routehealth.Global, time.Minute, "connection failed earlier")
	w := exactRequest(p, "openai", `{"model":"deepseek-v4-flash","messages":[]}`)
	if w.Code != 200 {
		t.Fatalf("later cycle did not recover: %d %s", w.Code, w.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	// All four keys failed and now score zero. Oldest failures get the next
	// recovery turns; the stale successful cache cannot pin their priority.
	want := []string{"known/proven", "known/unused", "unknown/new", "dead/failed", "known/proven", "known/unused"}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("routing order = %v, want %v", calls, want)
	}
	if !p.keyReady(known, "proven", model) || !p.keyReady(known, "unused", model) {
		t.Fatal("a transient server failure permanently cooled credentials")
	}
}

func TestRetryCycleTriesAnotherKeyAfterCachedKeyTimesOut(t *testing.T) {
	var mu sync.Mutex
	var keys []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mu.Lock()
		keys = append(keys, key)
		mu.Unlock()
		if key == "silent" {
			select {
			case <-r.Context().Done():
			case <-time.After(4 * time.Second):
			}
			return
		}
		io.WriteString(w, openaiReply)
	}))
	defer server.Close()
	up := &config.Upstream{ID: "up", Enabled: true, AuthMode: "swap", BaseURL: server.URL, Models: []string{"m"}, APIKeys: []string{"silent", "working"}}
	p := protocolGateway(t, up)
	p.setCachedUpstream("openai", "m", up, "silent", "m")
	if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.ResponseStartTimeoutSeconds = 1; return nil }); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[]}`)).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer client-key")
	r.Header.Set("X-Aisense-Routing", "exact")
	w := httptest.NewRecorder()
	p.ServeOpenAI(w, r)
	if w.Code != 200 || w.Body.Len() == 0 {
		t.Fatalf("a silent cached credential hid the working key: %d %s", w.Code, w.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(keys, []string{"silent", "working"}) {
		t.Fatalf("keys = %v", keys)
	}
}

func TestRetryCyclesRespectShortCredentialCooldown(t *testing.T) {
	var calls atomic.Int32
	var first, second time.Time
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			first = time.Now()
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(429)
			io.WriteString(w, `{"error":{"message":"rate limit exceeded"}}`)
			return
		}
		second = time.Now()
		io.WriteString(w, openaiReply)
	}))
	defer server.Close()
	p := protocolGateway(t, &config.Upstream{ID: "limited", Enabled: true, AuthMode: "swap", APIKeys: []string{"key"}, BaseURL: server.URL, Models: []string{"m"}})
	w := exactRequest(p, "openai", `{"model":"m","messages":[]}`)
	if w.Code != 200 || calls.Load() != 2 || second.Sub(first) < time.Second {
		t.Fatalf("rate limit was ignored or never retried: status=%d calls=%d gap=%s", w.Code, calls.Load(), second.Sub(first))
	}
}

func TestRetryCyclesAreBoundedWithoutTotalStartupDeadline(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(503)
		io.WriteString(w, `{"error":{"message":"server unavailable"}}`)
	}))
	defer server.Close()
	p := protocolGateway(t, &config.Upstream{ID: "down", Enabled: true, AuthMode: "none", BaseURL: server.URL, Models: []string{"m"}})
	p.Cfg.Update(func(c *config.Config) error { c.Routing.RequestStartTimeoutSeconds = 0; return nil })
	start := time.Now()
	w := exactRequest(p, "openai", `{"model":"m","messages":[]}`)
	if w.Code != 503 || calls.Load() != fallbackRoutingCycles || time.Since(start) < 700*time.Millisecond || time.Since(start) > 4*time.Second {
		t.Fatalf("unbounded or immediate retries: status=%d calls=%d elapsed=%s", w.Code, calls.Load(), time.Since(start))
	}
}

func TestRetryCycleWaitIsCancelledByWholeRequestDeadline(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(429)
		io.WriteString(w, `{"error":{"message":"rate limit exceeded"}}`)
	}))
	defer server.Close()
	p := protocolGateway(t, &config.Upstream{ID: "limited", Enabled: true, AuthMode: "none", BaseURL: server.URL, Models: []string{"m"}})
	p.Cfg.Update(func(c *config.Config) error { c.Routing.RequestStartTimeoutSeconds = 1; return nil })
	start := time.Now()
	w := exactRequest(p, "openai", `{"model":"m","messages":[]}`)
	if w.Code != 504 || calls.Load() != 1 || time.Since(start) > 3*time.Second {
		t.Fatalf("deadline did not interrupt the retry wait: status=%d calls=%d elapsed=%s", w.Code, calls.Load(), time.Since(start))
	}
}

func TestRetryCyclesDoNotRepeatModelNameRefusals(t *testing.T) {
	var refused, transient atomic.Int32
	missing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refused.Add(1)
		w.WriteHeader(404)
		io.WriteString(w, `{"error":{"message":"model not found"}}`)
	}))
	defer missing.Close()
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		transient.Add(1)
		w.WriteHeader(503)
		io.WriteString(w, `{"error":{"message":"server unavailable"}}`)
	}))
	defer down.Close()
	p := protocolGateway(t,
		&config.Upstream{ID: "missing", Enabled: true, AuthMode: "none", BaseURL: missing.URL, Models: []string{"m"}},
		&config.Upstream{ID: "down", Enabled: true, AuthMode: "none", BaseURL: down.URL, Models: []string{"m"}})
	p.Cfg.Update(func(c *config.Config) error { c.Routing.RequestStartTimeoutSeconds = 0; return nil })
	w := exactRequest(p, "openai", `{"model":"m","messages":[]}`)
	if w.Code != 503 || refused.Load() != 1 || transient.Load() != fallbackRoutingCycles {
		t.Fatalf("permanent refusal was retried: status=%d refused=%d transient=%d", w.Code, refused.Load(), transient.Load())
	}
}

func TestRetryCyclesRemainFiniteWithStartupDeadline(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 4 {
			w.WriteHeader(503)
			io.WriteString(w, `{"error":{"message":"server temporarily unavailable"}}`)
			return
		}
		io.WriteString(w, openaiReply)
	}))
	defer server.Close()
	p := protocolGateway(t, &config.Upstream{ID: "recovering", Enabled: true, AuthMode: "none", BaseURL: server.URL, Models: []string{"m"}})
	p.Cfg.Update(func(c *config.Config) error { c.Routing.RequestStartTimeoutSeconds = 5; return nil })
	w := exactRequest(p, "openai", `{"model":"m","messages":[]}`)
	if w.Code != 503 || calls.Load() != fallbackRoutingCycles {
		t.Fatalf("the outer deadline reopened an exhausted credential: status=%d calls=%d", w.Code, calls.Load())
	}
}

func TestRetryCyclesKeepTransientKeyWhenAnotherKeyRejectsModelName(t *testing.T) {
	var mu sync.Mutex
	var keys []string
	var recoveringCalls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mu.Lock()
		keys = append(keys, key)
		if key == "recovering" {
			recoveringCalls++
		}
		count := recoveringCalls
		mu.Unlock()
		if key == "no-model" {
			w.WriteHeader(404)
			io.WriteString(w, `{"error":{"message":"model not found"}}`)
			return
		}
		if count == 1 {
			w.WriteHeader(503)
			io.WriteString(w, `{"error":{"message":"server temporarily unavailable"}}`)
			return
		}
		io.WriteString(w, openaiReply)
	}))
	defer server.Close()
	p := protocolGateway(t, &config.Upstream{ID: "up", Enabled: true, AuthMode: "swap", BaseURL: server.URL, Models: []string{"m"}, APIKeys: []string{"recovering", "no-model"}})
	w := exactRequest(p, "openai", `{"model":"m","messages":[]}`)
	mu.Lock()
	defer mu.Unlock()
	if w.Code != 200 || !reflect.DeepEqual(keys, []string{"recovering", "no-model", "recovering"}) {
		t.Fatalf("one account's catalog hid another key's recovery: status=%d keys=%v", w.Code, keys)
	}
}

func TestModelUnavailableOnOneCredentialTriesOtherReadyKeys(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if strings.HasSuffix(r.Header.Get("Authorization"), "unavailable") {
			w.WriteHeader(503)
			io.WriteString(w, `{"error":{"message":"Upstream request failed: Model is unavailable."}}`)
			return
		}
		io.WriteString(w, openaiReply)
	}))
	defer server.Close()
	up := &config.Upstream{ID: "up", Enabled: true, AuthMode: "swap", BaseURL: server.URL, Models: []string{"m"}, APIKeys: []string{"unavailable", "working"}}
	p := protocolGateway(t, up)
	w := exactRequest(p, "openai", `{"model":"m","messages":[]}`)
	if w.Code != 200 || calls.Load() != 2 || !p.keyReady(up, "unavailable", "m") {
		t.Fatalf("temporary model outage hid other keys or damaged account health: status=%d calls=%d", w.Code, calls.Load())
	}
}

func TestConnectionFailureOnOneCredentialTriesAnotherKey(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		calls.Add(1)
		if strings.HasSuffix(r.Header.Get("Authorization"), "broken") {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			conn.Close()
			return
		}
		io.WriteString(w, openaiReply)
	}))
	defer server.Close()
	p := protocolGateway(t, &config.Upstream{ID: "up", Enabled: true, AuthMode: "swap", BaseURL: server.URL, Models: []string{"m"}, APIKeys: []string{"broken", "working"}})
	w := exactRequest(p, "openai", `{"model":"m","messages":[]}`)
	if w.Code != 200 || calls.Load() != 2 {
		t.Fatalf("connection failure did not rotate credentials: status=%d calls=%d", w.Code, calls.Load())
	}
}
