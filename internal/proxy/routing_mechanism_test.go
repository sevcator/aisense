package proxy

import (
	"context"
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

func TestProvenEndpointIsTriedBeforeAnotherProvidersUnknownKeyPool(t *testing.T) {
	const model = "glm-5.3-flash"
	var unknown, proven atomic.Int32
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer old" {
			w.WriteHeader(401)
			io.WriteString(w, `{"error":{"message":"Invalid API key"}}`)
			return
		}
		unknown.Add(1)
		w.WriteHeader(503)
		io.WriteString(w, `{"error":{"message":"server unavailable"}}`)
	}))
	defer a.Close()
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proven.Add(1)
		io.WriteString(w, openaiReply)
	}))
	defer b.Close()
	first := &config.Upstream{ID: "first", Enabled: true, AuthMode: "swap", BaseURL: a.URL, Models: []string{model}, APIKeys: []string{"old", "unknown-1", "unknown-2", "unknown-3"}, Priority: 1}
	second := &config.Upstream{ID: "second", Enabled: true, AuthMode: "swap", BaseURL: b.URL, Models: []string{model}, APIKeys: []string{"verified"}, Priority: 2}
	p := protocolGateway(t, first, second)
	p.setCachedUpstream("openai", model, second, "verified", model)
	p.setCachedUpstream("openai", model, first, "old", model)
	w := exactRequest(p, "openai", `{"model":"glm-5.3-flash","messages":[]}`)
	if w.Code != 200 || proven.Load() != 1 || unknown.Load() != 0 {
		t.Fatalf("unverified keys delayed a proven alternative: status=%d proven=%d unknown=%d", w.Code, proven.Load(), unknown.Load())
	}
}

func TestExpiredRateLimitAllowsOnlyOneConcurrentRecoveryAttempt(t *testing.T) {
	entered, release := make(chan struct{}, 2), make(chan struct{})
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		calls.Add(1)
		entered <- struct{}{}
		select {
		case <-release:
			io.WriteString(w, openaiReply)
		case <-r.Context().Done():
		}
	}))
	defer api.Close()
	up := &config.Upstream{ID: "limited", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: []string{"m"}}
	p := protocolGateway(t, up)
	p.markCredentialFailure(up, "", "m", rateFailure(429, `{"error":{"message":"rate limit"}}`, "0"))
	p.upstreamKeyMu.Lock()
	state := p.upstreamKeys[up.ID]
	rest := state.rateLimits[rateModelKey("m", "")]
	rest.until = time.Now().Add(-time.Second)
	state.rateLimits[rateModelKey("m", "")] = rest
	p.upstreamKeyMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	finished := make(chan struct{})
	defer func() {
		cancel()
		close(release)
		<-finished
	}()
	go func() {
		defer close(finished)
		p.forwardOnce(up, "openai", "/v1", httptest.NewRequest("POST", "/v1/chat/completions", nil).WithContext(ctx), []byte(`{"model":"m","messages":[]}`), nil, httptest.NewRecorder())
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("first recovery did not reach the provider")
	}
	var wg sync.WaitGroup
	var rejected atomic.Int32
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			second, stop := context.WithTimeout(ctx, 100*time.Millisecond)
			defer stop()
			fr, _ := p.forwardOnce(up, "openai", "/v1", httptest.NewRequest("POST", "/v1/chat/completions", nil).WithContext(second), []byte(`{"model":"m","messages":[]}`), nil, httptest.NewRecorder())
			if fr != nil && fr.cooling {
				rejected.Add(1)
			}
		}()
	}
	wg.Wait()
	if calls.Load() != 1 || rejected.Load() != 16 {
		t.Fatalf("a cooldown expiry caused a retry burst: calls=%d locally_waiting=%d", calls.Load(), rejected.Load())
	}
}

func TestConcurrentRequestsUseIdleProvenCredentials(t *testing.T) {
	entered, release := make(chan struct{}, 1), make(chan struct{})
	var idleCalls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		if r.Header.Get("Authorization") == "Bearer recent" {
			entered <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		} else {
			idleCalls.Add(1)
		}
		io.WriteString(w, openaiReply)
	}))
	defer api.Close()
	up := &config.Upstream{ID: "pool", Enabled: true, AuthMode: "swap", BaseURL: api.URL, Models: []string{"m"}, APIKeys: []string{"idle", "recent"}}
	p := protocolGateway(t, up)
	p.setCachedUpstream("openai", "m", up, "idle", "m")
	p.setCachedUpstream("openai", "m", up, "recent", "m")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	finished := make(chan struct{})
	defer func() { cancel(); close(release); <-finished }()
	go func() {
		defer close(finished)
		p.forwardOnce(up, "openai", "/v1", httptest.NewRequest("POST", "/v1/chat/completions", nil).WithContext(ctx), []byte(`{"model":"m","messages":[]}`), nil, httptest.NewRecorder())
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		ordered := p.preferSuccessfulCredential("openai", "m", up, p.upstreamKeyOrder(up, "m"))
		first := "[none]"
		if len(ordered) > 0 {
			first = "idle"
			if ordered[0] == "recent" {
				first = "recent"
			}
		}
		var idleAt, recentAt int64
		for _, entry := range p.successfulRouteEntries("openai", "m") {
			switch entry.KeyFingerprint {
			case config.KeyFingerprint("idle"):
				idleAt = entry.CachedAt.UnixNano()
			case config.KeyFingerprint("recent"):
				recentAt = entry.CachedAt.UnixNano()
			}
		}
		t.Fatalf("the most recent proven credential was not selected: preferred=%s idle_calls=%d idle_at=%d recent_at=%d", first, idleCalls.Load(), idleAt, recentAt)
	}
	fr, err := p.forwardOnce(up, "openai", "/v1", httptest.NewRequest("POST", "/v1/chat/completions", nil).WithContext(ctx), []byte(`{"model":"m","messages":[]}`), nil, httptest.NewRecorder())
	if err != nil || fr == nil || fr.status != 200 || idleCalls.Load() != 1 {
		t.Fatalf("a busy credential hid an idle proven key: err=%v result=%+v idle_calls=%d", err, fr, idleCalls.Load())
	}
}

func TestRateRecoveryWaitWakesOnReleaseAndHonorsCancellation(t *testing.T) {
	for _, cancelWait := range []bool{false, true} {
		t.Run(map[bool]string{false: "release", true: "cancel"}[cancelWait], func(t *testing.T) {
			up := &config.Upstream{ID: "pool", Enabled: true, AuthMode: "swap", BaseURL: "https://fixture.invalid", Models: []string{"m"}, APIKeys: []string{"key"}}
			p := protocolGateway(t, up)
			expireCredentialRateLimit(t, p, up, "key", "m", "rate limit")
			release, _, admitted := p.acquireCredential(up, "key", "m")
			if !admitted {
				t.Fatal("recovery was not admitted")
			}
			defer release()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			ctx = context.WithValue(ctx, requestStartDeadlineKey{}, time.Now().Add(2*time.Second))
			summary := &attemptSummary{}
			p.scheduleCredentialRetry(httptest.NewRequest("POST", "/", nil).WithContext(ctx), up, "m", summary)
			if !summary.retryAt.IsZero() || len(summary.wakeups) != 1 {
				t.Fatal("a busy recovery should await release, without a fabricated cooldown")
			}
			if cancelWait {
				cancel()
			} else {
				release()
			}
			// At cycle 6 a poll would sleep five seconds. A release must wake
			// immediately, and cancellation must never authorize another turn.
			if again := summary.nextCycle(ctx, 6); again == cancelWait {
				t.Fatalf("incorrect recovery wait result: again=%v canceled=%v", again, cancelWait)
			}
		})
	}
}

func TestAllTemporaryRateLimitsRetainSerializationAfterRecovery(t *testing.T) {
	for _, tc := range []struct {
		message string
		serial  bool
	}{{"rate limit exceeded", true}, {"concurrent request limit exceeded", true}} {
		t.Run(tc.message, func(t *testing.T) {
			up := &config.Upstream{ID: "pool", Enabled: true, AuthMode: "swap", BaseURL: "https://fixture.invalid", Models: []string{"glm-5.3-flash", "glm-5.3"}, APIKeys: []string{"limited", "other"}}
			p := protocolGateway(t, up)
			expireCredentialRateLimit(t, p, up, "limited", "glm-5.3-flash", tc.message)
			p.clearCredentialRateLimit(up, "limited", "glm-5.3-flash", time.Now())
			release, _, admitted := p.acquireCredential(up, "limited", "glm-5.3-flash")
			if !admitted {
				t.Fatal("first recovered attempt was not admitted")
			}
			defer release()
			second, wake, admitted := p.acquireCredential(up, "limited", "glm-5.3-flash-thinking")
			if second != nil {
				defer second()
			}
			if admitted == tc.serial || tc.serial && wake == nil {
				t.Fatalf("concurrency evidence was not respected: serial=%v admitted=%v", tc.serial, admitted)
			}
			for _, other := range []struct{ key, model string }{{"other", "glm-5.3-flash"}, {"limited", "glm-5.3"}} {
				free, _, ok := p.acquireCredential(up, other.key, other.model)
				if !ok {
					t.Fatal("a concurrency restriction leaked to another credential or model")
				}
				free()
			}
		})
	}
}

func TestEditedEndpointDoesNotInheritInFlightRecovery(t *testing.T) {
	up := &config.Upstream{ID: "pool", Enabled: true, AuthMode: "swap", BaseURL: "https://old.invalid", Models: []string{"m"}, APIKeys: []string{"key"}}
	p := protocolGateway(t, up)
	expireCredentialRateLimit(t, p, up, "key", "m", "concurrent request limit exceeded")
	oldRelease, _, admitted := p.acquireCredential(up, "key", "m")
	if !admitted {
		t.Fatal("old recovery was not admitted")
	}
	defer oldRelease()
	if err := p.Cfg.Update(func(c *config.Config) error { c.Upstreams[0].BaseURL = "https://edited.invalid"; return nil }); err != nil {
		t.Fatal(err)
	}
	current := p.Cfg.Get().Upstreams[0]
	expireCredentialRateLimit(t, p, current, "key", "m", "concurrent request limit exceeded")
	newRelease, _, admitted := p.acquireCredential(current, "key", "m")
	if !admitted {
		t.Fatal("edited endpoint inherited the old request's activity")
	}
	defer newRelease()
	oldRelease()
	oldRelease() // Cleanup is idempotent and belongs to the old snapshot.
	if wrong, _, admitted := p.acquireCredential(current, "key", "m"); admitted {
		wrong()
		t.Fatal("releasing the old endpoint admitted a duplicate on the new one")
	}
	newRelease()
	if free, _, admitted := p.acquireCredential(current, "key", "m"); admitted {
		free()
	} else {
		t.Fatal("the new request's release did not unblock its own endpoint")
	}
}

func expireCredentialRateLimit(t *testing.T, p *Proxy, up *config.Upstream, key, model, message string) {
	t.Helper()
	p.markCredentialFailure(up, key, model, rateFailure(429, `{"error":{"message":"`+message+`"}}`, "1"))
	p.upstreamKeyMu.Lock()
	defer p.upstreamKeyMu.Unlock()
	state := p.upstreamKeys[up.ID]
	rest := state.rateLimits[rateModelKey(model, key)]
	rest.until = time.Now().Add(-time.Second)
	state.rateLimits[rateModelKey(model, key)] = rest
}

func TestCredentialAdmissionRechecksEditedRestrictions(t *testing.T) {
	for _, restriction := range []string{"disabled", "removed-key", "blocked-model", "blocked-key-model"} {
		t.Run(restriction, func(t *testing.T) {
			up := &config.Upstream{ID: "pool", Enabled: true, AuthMode: "swap", BaseURL: "https://fixture.invalid", Models: []string{"m"}, APIKeys: []string{"key", "other"}}
			p := protocolGateway(t, up)
			if err := p.Cfg.Update(func(c *config.Config) error {
				u := c.Upstreams[0]
				switch restriction {
				case "disabled":
					u.Enabled = false
				case "removed-key":
					u.APIKeys = []string{"other"}
				case "blocked-model":
					u.BlockedModels = []string{"m"}
				case "blocked-key-model":
					u.KeyBlockedModels = map[string][]string{config.KeyFingerprint("key"): {"m"}}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if release, _, admitted := p.acquireCredential(up, "key", "m"); admitted {
				release()
				t.Fatal("a stale routing snapshot bypassed a newly edited restriction")
			}
		})
	}
}

func TestQueuedRecoveryRequestWaitsForReleaseOrCancellation(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		t.Run(map[bool]string{false: "release", true: "cancel"}[canceled], func(t *testing.T) {
			var calls atomic.Int32
			var released atomic.Bool
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if !released.Load() {
					t.Error("queued request reached a credential before its recovery lease was released")
				}
				io.WriteString(w, openaiReply)
			}))
			defer api.Close()
			up := &config.Upstream{ID: "busy", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: []string{"m"}}
			p := protocolGateway(t, up)
			expireCredentialRateLimit(t, p, up, "", "m", "rate limit")
			release, _, admitted := p.acquireCredential(up, "", "m")
			if !admitted {
				t.Fatal("could not occupy the recovery credential")
			}
			defer release()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			changed := make(chan struct{})
			go func() {
				defer close(changed)
				select {
				case <-time.After(50 * time.Millisecond):
					if canceled {
						cancel()
					} else {
						released.Store(true)
						release()
					}
				case <-ctx.Done():
				}
			}()
			defer func() { cancel(); <-changed }()
			r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[]}`)).WithContext(ctx)
			r.Header.Set("Authorization", "Bearer client-key")
			r.Header.Set("X-Aisense-Routing", "exact")
			w := httptest.NewRecorder()
			p.ServeOpenAI(w, r)
			if canceled {
				if calls.Load() != 0 || w.Body.Len() != 0 {
					t.Fatalf("cancellation retried a busy provider or wrote a false timeout: calls=%d body=%s", calls.Load(), w.Body.String())
				}
			} else if w.Code != 200 || calls.Load() != 1 {
				t.Fatalf("queued request did not resume after release: status=%d calls=%d", w.Code, calls.Load())
			}
		})
	}
}

type flushSignalWriter struct {
	*httptest.ResponseRecorder
	flushed chan struct{}
	once    sync.Once
}

func (w *flushSignalWriter) Flush() {
	w.ResponseRecorder.Flush()
	w.once.Do(func() { close(w.flushed) })
}

func TestRecoveryLeaseRemainsHeldUntilStreamingCompletes(t *testing.T) {
	end := make(chan struct{})
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"choices":[{"delta":{"content":"`+strings.Repeat("answer ", 100)+`"}}]}`+"\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-end:
			io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		case <-r.Context().Done():
		}
	}))
	defer api.Close()
	up := &config.Upstream{ID: "stream", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: []string{"m"}}
	p := protocolGateway(t, up)
	expireCredentialRateLimit(t, p, up, "", "m", "concurrent request limit exceeded")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	w := &flushSignalWriter{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{})}
	finished := make(chan struct{})
	var finish sync.Once
	finishStream := func() { finish.Do(func() { close(end) }) }
	defer func() { cancel(); finishStream(); <-finished }()
	go func() {
		defer close(finished)
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m","stream":true,"messages":[]}`)).WithContext(ctx)
		r.Header.Set("Authorization", "Bearer client-key")
		r.Header.Set("X-Aisense-Routing", "exact")
		p.ServeOpenAI(w, r)
	}()
	select {
	case <-w.flushed:
	case <-ctx.Done():
		t.Fatal("the first useful output was not streamed")
	}
	if free, _, admitted := p.acquireCredential(up, "", "m"); admitted {
		free()
		t.Fatal("starting an answer released the credential while its stream was still active")
	}
	finishStream()
	<-finished
	if w.Code != 200 || !strings.Contains(w.Body.String(), "[DONE]") || calls.Load() != 1 || !p.keyReady(up, "", "m") {
		t.Fatalf("stream completion failed or leaked its lease: status=%d calls=%d", w.Code, calls.Load())
	}
}

func TestKeyStartupAllowanceResetsAcrossCredentialStages(t *testing.T) {
	var provenCalls, remainingCalls, fallbackCalls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		proven := r.Header.Get("Authorization") == "Bearer proven"
		delay := 800 * time.Millisecond
		if proven {
			provenCalls.Add(1)
			delay = 400 * time.Millisecond
		} else {
			remainingCalls.Add(1)
		}
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
		if proven {
			w.WriteHeader(503)
			io.WriteString(w, `{"error":{"message":"server temporarily unavailable"}}`)
		} else {
			io.WriteString(w, openaiReply)
		}
	}))
	defer api.Close()
	missing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		io.WriteString(w, `{"error":{"message":"model not found"}}`)
	}))
	defer missing.Close()
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackCalls.Add(1)
		w.WriteHeader(503)
		io.WriteString(w, `{"error":{"message":"server temporarily unavailable"}}`)
	}))
	defer fallback.Close()
	up := &config.Upstream{ID: "pool", Enabled: true, AuthMode: "swap", BaseURL: api.URL, Models: []string{"m"}, APIKeys: []string{"proven", "remaining"}, Priority: 1}
	other := &config.Upstream{ID: "other-proof", Enabled: true, AuthMode: "none", BaseURL: missing.URL, Models: []string{"m"}, Priority: 2}
	last := &config.Upstream{ID: "fallback", Enabled: true, AuthMode: "none", BaseURL: fallback.URL, Models: []string{"m"}, Priority: 3}
	p := protocolGateway(t, up, other, last)
	p.setCachedUpstream("openai", "m", other, "", "m")
	p.setCachedUpstream("openai", "m", up, "proven", "m")
	if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.ResponseStartTimeoutSeconds = 1; return nil }); err != nil {
		t.Fatal(err)
	}
	w := exactRequest(p, "openai", `{"model":"m","messages":[]}`)
	if w.Code != 200 || provenCalls.Load() != 1 || remainingCalls.Load() != 1 || fallbackCalls.Load() != 1 {
		t.Fatalf("the next key did not receive its own startup allowance: status=%d proven=%d remaining=%d fallback=%d", w.Code, provenCalls.Load(), remainingCalls.Load(), fallbackCalls.Load())
	}
}

func TestTorAffinityMatchesFirstPlannedCredentialStage(t *testing.T) {
	const model = "glm-5.3-flash"
	var unprovenCalls, provenCalls atomic.Int32
	unknown := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		unprovenCalls.Add(1)
		io.WriteString(w, openaiReply)
	}))
	defer unknown.Close()
	known := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		provenCalls.Add(1)
		io.WriteString(w, openaiReply)
	}))
	defer known.Close()
	a := &config.Upstream{ID: "base-proof", Enabled: true, AuthMode: "none", UseProxy: true, BaseURL: unknown.URL, Models: []string{model, model + "-fast"}, Priority: 1}
	b := &config.Upstream{ID: "variant-proof", Enabled: true, AuthMode: "none", UseProxy: true, BaseURL: known.URL, Models: []string{model, model + "-fast"}, Priority: 2}
	p := protocolGateway(t, a, b)
	if err := p.Cfg.Update(func(c *config.Config) error { c.Models.FastMode = true; return nil }); err != nil {
		t.Fatal(err)
	}
	p.setCachedUpstream("openai", model, b, "", model+"-fast")
	p.setCachedUpstream("openai", model, a, "", model)
	body := []byte(`{"model":"glm-5.3-flash","messages":[]}`)
	w := protocolRequest(p, "openai", string(body))
	if w.Code != 200 || provenCalls.Load() != 1 || unprovenCalls.Load() != 0 {
		t.Fatalf("live route plan ignored proven variant: status=%d proven=%d unproven=%d", w.Code, provenCalls.Load(), unprovenCalls.Load())
	}
}

func TestRecoverySubscriptionLimitCannotLoseAllWakeups(t *testing.T) {
	summary := &attemptSummary{}
	for range 256 {
		summary.waitFor(make(chan struct{}))
	}
	untracked := make(chan struct{})
	summary.waitFor(untracked)
	close(untracked)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, requestStartDeadlineKey{}, time.Now().Add(time.Second))
	if !summary.nextCycle(ctx, 1) {
		t.Fatal("a recovery release beyond the subscription bound stalled until the entire request deadline")
	}
}

func TestModelSpecificRefusalPreservesEndpointHealthForOtherModels(t *testing.T) {
	for _, tc := range []struct {
		status  int
		message string
	}{{404, "model not found"}, {403, "This model requires a paid plan"}, {503, "Model is temporarily unavailable"}} {
		t.Run(tc.message, func(t *testing.T) {
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				io.WriteString(w, `{"error":{"message":"`+tc.message+`"}}`)
			}))
			defer api.Close()
			up := &config.Upstream{ID: "pool", Enabled: true, AuthMode: "swap", BaseURL: api.URL, Models: []string{"refused", "working"}, APIKeys: []string{"key"}}
			p := protocolGateway(t, up)
			if err := p.Cfg.ObserveUpstreamHealth(up, true); err != nil {
				t.Fatal(err)
			}
			fr, err := p.forwardOnce(up, "openai", "/v1", httptest.NewRequest("POST", "/v1/chat/completions", nil), []byte(`{"model":"refused","messages":[]}`), nil, httptest.NewRecorder())
			if err != nil || fr == nil || fr.status != tc.status || p.Cfg.Get().Upstreams[0].Health.Status != "available" || !p.keyReady(up, "key", "working") {
				t.Fatalf("a model-specific failure downgraded other models: err=%v result=%+v", err, fr)
			}
		})
	}
}

func TestQueuedRecoveryFindsNewlyAddedCredentialBeforeOldStreamEnds(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer new" {
			t.Error("the occupied recovery credential was reused")
		}
		io.WriteString(w, openaiReply)
	}))
	defer api.Close()
	up := &config.Upstream{ID: "pool", Enabled: true, AuthMode: "swap", BaseURL: api.URL, Models: []string{"m"}, APIKeys: []string{"busy"}}
	p := protocolGateway(t, up)
	expireCredentialRateLimit(t, p, up, "busy", "m", "rate limit")
	release, _, admitted := p.acquireCredential(up, "busy", "m")
	if !admitted {
		t.Fatal("could not occupy the old recovery credential")
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	updated := make(chan error, 1)
	go func() {
		select {
		case <-time.After(50 * time.Millisecond):
			updated <- p.Cfg.Update(func(c *config.Config) error {
				c.Upstreams[0].APIKeys = append(c.Upstreams[0].APIKeys, "new")
				return nil
			})
		case <-ctx.Done():
			updated <- ctx.Err()
		}
	}()
	defer func() {
		cancel()
		if err := <-updated; err != nil {
			t.Error(err)
		}
	}()
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[]}`)).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer client-key")
	r.Header.Set("X-Aisense-Routing", "exact")
	w := httptest.NewRecorder()
	p.ServeOpenAI(w, r)
	if w.Code != 200 || w.Body.Len() == 0 || calls.Load() != 1 || ctx.Err() != nil {
		t.Fatalf("an added key was hidden behind an unrelated active stream: status=%d calls=%d ctx=%v", w.Code, calls.Load(), ctx.Err())
	}
}
