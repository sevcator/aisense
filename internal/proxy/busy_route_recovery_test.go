package proxy

import (
	"context"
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

func TestParallelSearchResumesWorkingKeyWhileColdEndpointIsSilent(t *testing.T) {
	var workingCalls atomic.Int32
	working := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		workingCalls.Add(1)
		io.WriteString(w, parallelReply)
	}))
	defer working.Close()
	entered := make(chan struct{}, 1)
	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		entered <- struct{}{}
		<-r.Context().Done()
	}))
	defer silent.Close()
	a := &config.Upstream{ID: "working", Enabled: true, BaseURL: working.URL, AuthMode: "swap", APIKeys: []string{"known"}, Models: []string{"glm-5.3"}}
	b := &config.Upstream{ID: "cold", Enabled: true, BaseURL: silent.URL, AuthMode: "none", Models: []string{"glm-5.3"}}
	p := protocolGateway(t, a, b)
	enableParallelSearch(t, p)
	p.setCachedUpstream("openai", "glm-5.3", a, "known", "glm-5.3")
	p.Health.RecordKeyResponse(a, "glm-5.3", config.KeyFingerprint("known"), time.Now().Add(-time.Minute), 100*time.Millisecond)
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Routing.RequestStartTimeoutSeconds = 2
		c.Routing.ResponseStartTimeoutSeconds = 4
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	release, _, admitted := p.acquireCredential(a, "known", "glm-5.3")
	if !admitted {
		t.Fatal("could not occupy the known working credential")
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	unblocked := make(chan struct{})
	go func() {
		defer close(unblocked)
		select {
		case <-entered:
			time.Sleep(80 * time.Millisecond)
			release()
		case <-ctx.Done():
		}
	}()
	started := time.Now()
	w := exactRequest(p, "openai", parallelBody)
	cancel()
	<-unblocked
	if w.Code != http.StatusOK || workingCalls.Load() != 1 || time.Since(started) > 1500*time.Millisecond {
		t.Fatalf("released working key waited behind a silent cold endpoint: status=%d working_calls=%d elapsed=%s", w.Code, workingCalls.Load(), time.Since(started))
	}
}

func TestParallelSearchRechecksKnownCooldownBeforeColdSearchFinishes(t *testing.T) {
	var workingCalls atomic.Int32
	working := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		workingCalls.Add(1)
		io.WriteString(w, parallelReply)
	}))
	defer working.Close()
	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer silent.Close()
	a := &config.Upstream{ID: "working", Enabled: true, BaseURL: working.URL, AuthMode: "swap", APIKeys: []string{"known"}, Models: []string{"glm-5.3"}}
	b := &config.Upstream{ID: "cold", Enabled: true, BaseURL: silent.URL, AuthMode: "none", Models: []string{"glm-5.3"}}
	p := protocolGateway(t, a, b)
	enableParallelSearch(t, p)
	p.setCachedUpstream("openai", "glm-5.3", a, "known", "glm-5.3")
	p.Health.RecordKeyResponse(a, "glm-5.3", config.KeyFingerprint("known"), time.Now().Add(-time.Minute), 100*time.Millisecond)
	p.markCredentialFailure(a, "known", "glm-5.3", rateFailure(429, `{"error":{"message":"too many requests"}}`, "0"))
	p.Health.RecordKeyResponse(a, "glm-5.3", config.KeyFingerprint("known"), time.Now(), 0)
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Routing.RequestStartTimeoutSeconds = 2
		c.Routing.ResponseStartTimeoutSeconds = 4
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	w := exactRequest(p, "openai", parallelBody)
	if w.Code != http.StatusOK || workingCalls.Load() != 1 || time.Since(started) < 200*time.Millisecond || time.Since(started) > 1500*time.Millisecond {
		t.Fatalf("known cooldown recovery waited behind a silent cold endpoint: status=%d working_calls=%d elapsed=%s", w.Code, workingCalls.Load(), time.Since(started))
	}
}

func TestParallelSearchMakesRoomForReadyWorkingKey(t *testing.T) {
	for _, cooldown := range []bool{false, true} {
		t.Run(map[bool]string{false: "busy-key", true: "cooldown"}[cooldown], func(t *testing.T) {
			var workingCalls atomic.Int32
			working := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				workingCalls.Add(1)
				io.WriteString(w, parallelReply)
			}))
			defer working.Close()
			entered := make(chan struct{}, 2)
			silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				select {
				case entered <- struct{}{}:
				default:
				}
				<-r.Context().Done()
			}))
			defer silent.Close()
			up := &config.Upstream{ID: "working", Enabled: true, BaseURL: working.URL, AuthMode: "swap", APIKeys: []string{"known"}, Models: []string{"glm-5.3"}}
			cold := []*config.Upstream{
				{ID: "cold-one", Enabled: true, BaseURL: silent.URL + "/one", AuthMode: "none", Models: []string{"glm-5.3"}},
				{ID: "cold-two", Enabled: true, BaseURL: silent.URL + "/two", AuthMode: "none", Models: []string{"glm-5.3"}},
			}
			p := protocolGateway(t, up, cold[0], cold[1])
			enableParallelSearch(t, p)
			p.setCachedUpstream("openai", "glm-5.3", up, "known", "glm-5.3")
			p.Health.RecordKeyResponse(up, "glm-5.3", config.KeyFingerprint("known"), time.Now().Add(-time.Minute), 100*time.Millisecond)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if cooldown {
				p.markCredentialFailure(up, "known", "glm-5.3", rateFailure(429, `{"error":{"message":"too many requests"}}`, "0"))
				p.Health.RecordKeyResponse(up, "glm-5.3", config.KeyFingerprint("known"), time.Now(), 0)
			} else {
				release, _, admitted := p.acquireCredential(up, "known", "glm-5.3")
				if !admitted {
					t.Fatal("could not occupy the working key")
				}
				defer release()
				unblocked := make(chan struct{})
				go func() {
					defer close(unblocked)
					for range 2 {
						select {
						case <-entered:
						case <-ctx.Done():
							return
						}
					}
					release()
				}()
				defer func() { cancel(); <-unblocked }()
			}
			started := time.Now()
			w := exactRequest(p, "openai", parallelBody)
			if w.Code != http.StatusOK || workingCalls.Load() != 1 || time.Since(started) > 1500*time.Millisecond {
				t.Fatalf("cold requests occupied every lane after the working key became ready: status=%d working_calls=%d elapsed=%s", w.Code, workingCalls.Load(), time.Since(started))
			}
			for _, endpoint := range cold {
				if p.Health.FailureRank(endpoint, "glm-5.3") != 0 {
					t.Fatal("yielding an unused cold request damaged its health")
				}
				if score := p.Health.KeyHitchance(endpoint, "glm-5.3", config.KeyFingerprint("")); score.Percent != nil {
					t.Fatal("yielding an unused cold request trained a key failure")
				}
			}
		})
	}
}

func TestDeferredWorkingKeyStillHonorsUpdatedRestrictions(t *testing.T) {
	for _, restriction := range []string{"rate-extension", "key-removed", "key-blocked", "client-cancelled"} {
		t.Run(restriction, func(t *testing.T) {
			var calls atomic.Int32
			var sentModel atomic.Value
			working := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var body struct {
					Model string `json:"model"`
				}
				json.NewDecoder(r.Body).Decode(&body)
				sentModel.Store(body.Model)
				io.WriteString(w, parallelReply)
			}))
			defer working.Close()
			entered := make(chan struct{}, 1)
			silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				select {
				case entered <- struct{}{}:
				default:
				}
				<-r.Context().Done()
			}))
			defer silent.Close()
			up := &config.Upstream{ID: "working", Enabled: true, BaseURL: working.URL, AuthMode: "swap", APIKeys: []string{"known"}, Models: []string{"glm-5.3"}}
			p := protocolGateway(t, up, &config.Upstream{ID: "cold", Enabled: true, BaseURL: silent.URL, AuthMode: "none", Models: []string{"glm-5.3"}})
			enableParallelSearch(t, p)
			p.setCachedUpstream("openai", "glm-5.3", up, "known", "glm-5.3")
			p.Health.RecordKeyResponse(up, "glm-5.3", config.KeyFingerprint("known"), time.Now().Add(-time.Minute), 100*time.Millisecond)
			release, _, admitted := p.acquireCredential(up, "known", "glm-5.3")
			if !admitted {
				t.Fatal("could not occupy the working key")
			}
			defer release()
			ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
			defer cancel()
			changed := make(chan error, 1)
			go func() {
				select {
				case <-entered:
				case <-ctx.Done():
					changed <- ctx.Err()
					return
				}
				var err error
				switch restriction {
				case "rate-extension":
					p.markCredentialFailure(up, "known", "glm-5.3", rateFailure(429, `{"error":{"message":"too many requests"}}`, "2"))
				case "key-removed":
					err = p.Cfg.Update(func(c *config.Config) error { c.Upstreams[0].APIKeys = nil; return nil })
				case "key-blocked":
					blocked := append([]string(nil), p.combinedModelRoutes(up, "glm-5.3", nil)...)
					err = p.Cfg.Update(func(c *config.Config) error {
						c.Upstreams[0].KeyBlockedModels = map[string][]string{config.KeyFingerprint("known"): blocked}
						return nil
					})
				case "client-cancelled":
					cancel()
				}
				release()
				changed <- err
			}()
			r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(parallelBody)).WithContext(ctx)
			r.Header.Set("Authorization", "Bearer client-key")
			r.Header.Set("X-Aisense-Routing", "exact")
			p.ServeOpenAI(httptest.NewRecorder(), r)
			if err := <-changed; err != nil {
				t.Fatal(err)
			}
			if calls.Load() != 0 {
				t.Fatal("resuming a deferred key bypassed a new restriction", calls.Load(), sentModel.Load())
			}
		})
	}
}
