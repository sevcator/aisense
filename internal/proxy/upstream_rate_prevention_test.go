package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aisense/internal/config"
)

func TestMinuteRateLimitDoesNotRetryAfterTwoSeconds(t *testing.T) {
	up := &config.Upstream{ID: "limited", Enabled: true, AuthMode: "swap", BaseURL: "https://fixture.invalid", APIKeys: []string{"key"}, Models: []string{"glm-5.3", "other"}}
	p := protocolGateway(t, up)
	p.markCredentialFailure(up, "key", "glm-5.3", rateFailure(429, `{"error":{"message":"Model TPM/RPM limit exceeded"}}`, ""))
	if delay := time.Until(p.nextCredentialReady(up, "glm-5.3")); delay < 59*time.Second {
		t.Fatal("minute-based throttling was retried before its window could reset", delay)
	}
}

func TestRateLimitedLiveCredentialIsNotSentAgainByProbe(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(429)
		io.WriteString(w, `{"error":{"message":"requests per minute exceeded"}}`)
	}))
	defer api.Close()
	up := &config.Upstream{ID: "limited", Enabled: true, AuthMode: "swap", BaseURL: api.URL, APIKeys: []string{"key"}, Models: []string{"glm-5.3"}}
	p := protocolGateway(t, up)
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	if fr, err := p.forwardOnce(up, "openai", "/v1", r, []byte(parallelBody), nil, httptest.NewRecorder()); err != nil || fr.status != 429 {
		t.Fatal("initial throttle fixture failed", err)
	}
	resp, _ := p.TestRequest(context.Background(), up, "key", "chat/completions", []byte(parallelBody))
	if resp != nil {
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	if calls.Load() != 1 {
		t.Fatal("an endpoint probe ignored a live credential cooldown", calls.Load())
	}
}

func TestProbeRateLimitPreventsAnotherLiveRequest(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(429)
		io.WriteString(w, `{"error":{"message":"requests per minute exceeded"}}`)
	}))
	defer api.Close()
	up := &config.Upstream{ID: "limited", Enabled: true, AuthMode: "swap", BaseURL: api.URL, APIKeys: []string{"key"}, Models: []string{"glm-5.3"}}
	p := protocolGateway(t, up)
	resp, err := p.TestRequest(context.Background(), up, "key", "chat/completions", []byte(parallelBody))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	p.forwardOnce(up, "openai", "/v1", r, []byte(parallelBody), nil, httptest.NewRecorder())
	if calls.Load() != 1 {
		t.Fatal("a live request ignored the probe's provider cooldown", calls.Load())
	}
}

func TestSuccessfulResponseAtZeroCapacityPreventsNextRequest(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("X-RateLimit-Remaining-Requests", "0")
		w.Header().Set("X-RateLimit-Reset-Requests", "30s")
		io.WriteString(w, parallelReply)
	}))
	defer api.Close()
	up := &config.Upstream{ID: "limited", Enabled: true, AuthMode: "swap", BaseURL: api.URL, APIKeys: []string{"key"}, Models: []string{"glm-5.3"}}
	p := protocolGateway(t, up)
	for range 2 {
		r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
		p.forwardOnce(up, "openai", "/v1", r, []byte(parallelBody), nil, httptest.NewRecorder())
	}
	if calls.Load() != 1 {
		t.Fatal("aisense sent another request after the provider reported zero remaining capacity", calls.Load())
	}
}

func TestSuccessCannotEraseProviderResetBeforeItExpires(t *testing.T) {
	up := &config.Upstream{ID: "limited", Enabled: true, AuthMode: "swap", BaseURL: "https://fixture.invalid", APIKeys: []string{"key"}, Models: []string{"glm-5.3"}}
	p := protocolGateway(t, up)
	p.markCredentialFailure(up, "key", "glm-5.3", rateFailure(429, `{"error":{"message":"too many requests"}}`, "60"))
	p.clearCredentialRateLimit(up, "key", "glm-5.3", time.Now())
	if p.keyReady(up, "key", "glm-5.3") {
		t.Fatal("success erased an unexpired provider reset window")
	}
}

func TestConcurrentClientsDoNotBurstOneCredential(t *testing.T) {
	var calls, active, maximum, throttled atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		current := active.Add(1)
		defer active.Add(-1)
		for old := maximum.Load(); current > old; old = maximum.Load() {
			if maximum.CompareAndSwap(old, current) {
				break
			}
		}
		if current > 1 {
			throttled.Add(1)
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"error":{"message":"concurrent request limit exceeded"}}`)
			return
		}
		time.Sleep(30 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, parallelReply)
	}))
	defer api.Close()
	up := &config.Upstream{ID: "pool", Enabled: true, Type: "openai", AuthMode: "swap", BaseURL: api.URL, APIKeys: []string{"key"}, Models: []string{"glm-5.3"}, ModelsRefreshedAt: time.Now()}
	p := protocolGateway(t, up)
	enableParallelSearch(t, p)
	const clients = 20
	start := make(chan struct{})
	results := make(chan int, clients)
	var finished sync.WaitGroup
	for range clients {
		finished.Add(1)
		go func() {
			defer finished.Done()
			<-start
			results <- exactRequest(p, "openai", parallelBody).Code
		}()
	}
	close(start)
	finished.Wait()
	close(results)
	for status := range results {
		if status != http.StatusOK {
			t.Errorf("queued client failed: status=%d", status)
		}
	}
	if calls.Load() != clients || maximum.Load() != 1 || throttled.Load() != 0 {
		t.Fatalf("concurrent clients triggered provider throttling: calls=%d max_active=%d throttled=%d", calls.Load(), maximum.Load(), throttled.Load())
	}
}

func TestProbeWaitsForLiveLeaseAndOwnsBodyUntilConsumed(t *testing.T) {
	for _, cancelWait := range []bool{false, true} {
		t.Run(map[bool]string{false: "release", true: "cancel"}[cancelWait], func(t *testing.T) {
			var calls atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				io.WriteString(w, parallelReply)
			}))
			defer api.Close()
			up := &config.Upstream{ID: "pool", Enabled: true, AuthMode: "swap", BaseURL: api.URL, APIKeys: []string{"key"}, Models: []string{"glm-5.3"}}
			p := protocolGateway(t, up)
			release, _, admitted := p.acquireCredential(up, "key", "glm-5.3")
			if !admitted {
				t.Fatal("live request was not admitted")
			}
			defer release()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			type result struct {
				response *http.Response
				err      error
			}
			completed := make(chan result, 1)
			go func() {
				response, err := p.TestRequest(ctx, up, "key", "chat/completions", []byte(parallelBody))
				completed <- result{response, err}
			}()
			select {
			case result := <-completed:
				if result.response != nil {
					result.response.Body.Close()
				}
				t.Fatal("probe bypassed the active live lease")
			case <-time.After(30 * time.Millisecond):
			}
			if calls.Load() != 0 {
				t.Fatal("a queued probe sent traffic while the key was busy")
			}
			if cancelWait {
				cancel()
			} else {
				release()
			}
			var probe result
			select {
			case probe = <-completed:
			case <-time.After(time.Second):
				t.Fatal("queued probe did not wake on release or cancellation")
			}
			if cancelWait {
				if !errors.Is(probe.err, context.Canceled) || calls.Load() != 0 {
					t.Fatal("canceled probe sent traffic", probe.err, calls.Load())
				}
				return
			}
			if probe.err != nil || probe.response == nil {
				t.Fatal("released probe failed", probe.err)
			}
			defer probe.response.Body.Close()
			if free, wake, ok := p.acquireCredential(up, "key", "glm-5.3"); ok {
				free()
				t.Fatal("a probe released its lease before its response body was consumed")
			} else if wake == nil {
				t.Fatal("live request cannot await the probe's response body")
			}
			io.Copy(io.Discard, probe.response.Body)
			if free, _, ok := p.acquireCredential(up, "key", "glm-5.3"); ok {
				free()
			} else {
				t.Fatal("consuming the probe body did not release its credential")
			}
		})
	}
}

func TestIndependentCredentialsRetainParallelism(t *testing.T) {
	entered := make(chan struct{}, 3)
	release := make(chan struct{})
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		io.WriteString(w, parallelReply)
	}))
	defer api.Close()
	var finished sync.WaitGroup
	defer func() { close(release); finished.Wait() }()
	first := &config.Upstream{ID: "first", Enabled: true, AuthMode: "swap", BaseURL: api.URL, APIKeys: []string{"one", "two"}, Models: []string{"glm-5.3"}}
	second := &config.Upstream{ID: "second", Enabled: true, AuthMode: "swap", BaseURL: api.URL + "/other", APIKeys: []string{"one"}, Models: []string{"glm-5.3"}}
	p := protocolGateway(t, first, second)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, credential := range []struct {
		up  *config.Upstream
		key string
	}{{first, "one"}, {first, "two"}, {second, "one"}} {
		finished.Add(1)
		go func() {
			defer finished.Done()
			response, err := p.TestRequest(ctx, credential.up, credential.key, "chat/completions", []byte(parallelBody))
			if err == nil && response != nil {
				io.Copy(io.Discard, response.Body)
				response.Body.Close()
			}
		}()
	}
	for range 3 {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("independent keys or endpoints were serialized together")
		}
	}
}

func TestKeyWideRateLimitAppliesAcrossModelsAndRecovery(t *testing.T) {
	up := &config.Upstream{ID: "pool", Enabled: true, AuthMode: "swap", BaseURL: "https://fixture.invalid", APIKeys: []string{"key", "other"}, Models: []string{"glm-5.3", "other"}}
	p := protocolGateway(t, up)
	failure := rateFailure(429, `{"error":{"message":"too many requests"}}`, "60")
	failure.header.Set("X-RateLimit-Scope", "key")
	p.markCredentialFailure(up, "key", "glm-5.3", failure)
	if p.keyReady(up, "key", "other") || !p.keyReady(up, "other", "glm-5.3") {
		t.Fatal("key-wide throttling leaked to another key or missed another model")
	}
	p.upstreamKeyMu.Lock()
	state := p.upstreamKeys[up.ID]
	identity := rateModelKey("", "key")
	rest := state.rateLimits[identity]
	rest.until = time.Now().Add(-time.Second)
	state.rateLimits[identity] = rest
	p.upstreamKeyMu.Unlock()
	release, _, admitted := p.acquireCredential(up, "key", "glm-5.3")
	if !admitted {
		t.Fatal("key-wide recovery was not admitted after reset")
	}
	defer release()
	if free, wake, ok := p.acquireCredential(up, "key", "other"); ok {
		free()
		t.Fatal("two models raced the same key-wide recovery")
	} else if wake == nil {
		t.Fatal("a different model cannot await key-wide recovery")
	}
}

func TestProbeLogicalRateErrorClosesLiveGate(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"error":{"type":"rate_limit_error","message":"Too many requests; try again in 60 seconds"}}`)
	}))
	defer api.Close()
	up := &config.Upstream{ID: "pool", Enabled: true, AuthMode: "swap", BaseURL: api.URL, APIKeys: []string{"key"}, Models: []string{"glm-5.3"}}
	p := protocolGateway(t, up)
	response, err := p.TestRequest(context.Background(), up, "key", "chat/completions", []byte(parallelBody))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, response.Body)
	response.Body.Close()
	p.forwardOnce(up, "openai", "/v1", httptest.NewRequest("POST", "/v1/chat/completions", nil), []byte(parallelBody), nil, httptest.NewRecorder())
	if calls.Load() != 1 || time.Until(p.nextCredentialReady(up, "glm-5.3")) < 59*time.Second {
		t.Fatal("a rate error wrapped in HTTP 200 did not stop further sends", calls.Load())
	}
}

func TestBoundedRateStateCannotDropNewCooldowns(t *testing.T) {
	for _, successHeaders := range []bool{false, true} {
		t.Run(map[bool]string{false: "error", true: "success-headers"}[successHeaders], func(t *testing.T) {
			up := &config.Upstream{ID: "pool", Enabled: true, AuthMode: "swap", BaseURL: "https://fixture.invalid", APIKeys: []string{"key"}, Models: []string{"glm-5.3"}}
			p := protocolGateway(t, up)
			p.upstreamKeyMu.Lock()
			state := p.keyStateLocked(up)
			state.rateLimits = map[modelCredential]rateLimitRest{}
			for index := range 512 {
				state.rateLimits[rateModelKey(fmt.Sprint(index), "key")] = rateLimitRest{until: time.Now().Add(time.Minute)}
			}
			p.upstreamKeyMu.Unlock()
			if successHeaders {
				p.observeProviderRateHeaders(up, "key", "glm-5.3", http.Header{"X-Ratelimit-Remaining-Requests": {"0"}, "X-Ratelimit-Reset-Requests": {"60s"}})
			} else {
				p.markCredentialFailure(up, "key", "glm-5.3", rateFailure(429, `{"error":{"message":"too many requests"}}`, "60"))
			}
			if p.keyReady(up, "key", "glm-5.3") {
				t.Fatal("a full state cache reopened a throttled credential")
			}
			if release, err := p.acquireProbeCredential(context.Background(), up, "key", "glm-5.3"); !errors.Is(err, errProviderDeferred) {
				if release != nil {
					release()
				}
				t.Fatal("a full state cache let probes bypass the cooldown", err)
			}
			p.upstreamKeyMu.Lock()
			entries := len(state.rateLimits)
			p.upstreamKeyMu.Unlock()
			if entries != 512 {
				t.Fatal("rate state grew without a bound", entries)
			}
		})
	}
}
