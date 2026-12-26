package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aisense/internal/config"
)

func TestParallelRateRecoveryHonorsAdmissionAndDeadlines(t *testing.T) {
	for _, scenario := range []string{"valid", "unknown-history", "quota", "blocked", "removed", "edited", "expired-budget", "unbounded", "client-deadline", "long-retry-after", "retry-cap", "stale-limit"} {
		t.Run(scenario, func(t *testing.T) {
			up := &config.Upstream{ID: "limited", Enabled: true, BaseURL: "https://fixture.invalid", AuthMode: "swap", APIKeys: []string{"known"}, Models: []string{"glm-5.3"}}
			p := protocolGateway(t, up)
			fp := config.KeyFingerprint("known")
			if scenario != "unknown-history" {
				p.Health.RecordKeyResponse(up, "glm-5.3", fp, time.Now().Add(-time.Minute), time.Second)
			}
			visit := p.providerVisits("openai", "glm-5.3", p.Cfg.Get().Upstreams, nil, &attemptSummary{})[0]
			job := parallelJob{visit: visit, startedAt: time.Now().Add(-time.Second)}
			fr := rateFailure(429, `{"error":{"message":"rate limit exceeded"}}`, "0")
			if scenario == "quota" {
				fr = rateFailure(429, `{"error":{"message":"insufficient account balance"}}`, "0")
			}
			if scenario == "long-retry-after" {
				fr.header.Set("Retry-After", "60")
			}
			p.markCredentialFailure(up, "known", "glm-5.3", fr)
			p.Health.RecordKeyResponse(up, "glm-5.3", fp, time.Now(), 0)
			r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
			if scenario != "unbounded" {
				r = r.WithContext(context.WithValue(r.Context(), requestStartDeadlineKey{}, time.Now().Add(5*time.Second)))
			}
			if scenario == "client-deadline" {
				ctx, cancel := context.WithTimeout(r.Context(), 10*time.Millisecond)
				defer cancel()
				r = r.WithContext(ctx)
			}
			budget := &providerAllowance{budget: &startAllowance{deadline: time.Now().Add(5 * time.Second)}}
			if scenario == "expired-budget" {
				budget.budget.deadline = time.Now().Add(-time.Second)
			}
			if scenario == "retry-cap" {
				job.recoveries = maxParallelRateRecoveries
			}
			if scenario == "stale-limit" {
				job.startedAt = time.Now().Add(time.Second)
			}
			if scenario == "blocked" || scenario == "removed" || scenario == "edited" {
				if err := p.Cfg.Update(func(c *config.Config) error {
					switch scenario {
					case "blocked":
						c.Upstreams[0].KeyBlockedModels = map[string][]string{fp: {"glm-5.3"}}
					case "removed":
						c.Upstreams[0].APIKeys = []string{"replacement"}
					case "edited":
						c.Upstreams[0].BaseURL = "https://changed.invalid"
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			recovery, ok := p.rateRecoveryJob(r, job, budget)
			if ok != (scenario == "valid") {
				t.Fatal("rate recovery ignored its admission policy", scenario, ok)
			}
			if !ok {
				return
			}
			if recovery.visit.key != "known" || recovery.recoveries != 1 || time.Until(recovery.notBefore) < 100*time.Millisecond {
				t.Fatal("recovery changed credentials or ignored Retry-After", recovery.recoveries)
			}
			request := withCredentialVisit(withStartRoute(r, up, "glm-5.3"), recovery.visit, "glm-5.3")
			if timing := p.keyStartTiming(request, up, "glm-5.3"); timing.Samples != 1 || timing.Latency != time.Second {
				t.Fatal("a rate limit erased the key's successful response timing", timing)
			}
			if score := p.Health.KeyHitchance(up, "glm-5.3", fp); score.Percent == nil || *score.Percent != 0 {
				t.Fatal("scheduling recovery falsely marked the key alive", score)
			}
		})
	}
}

func TestParallelRateRecoveryRevisitsProvenKeyWhileFailedEndpointIsSilent(t *testing.T) {
	var calls atomic.Int32
	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(429)
			io.WriteString(w, `{"error":{"message":"too many requests"}}`)
			return
		}
		io.WriteString(w, parallelReply)
	}))
	defer limited.Close()
	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer silent.Close()
	a := &config.Upstream{ID: "limited", Enabled: true, BaseURL: limited.URL, AuthMode: "swap", APIKeys: []string{"known"}, Models: []string{"glm-5.3"}}
	b := &config.Upstream{ID: "silent", Enabled: true, BaseURL: silent.URL, AuthMode: "none", Models: []string{"glm-5.3"}}
	p := protocolGateway(t, a, b)
	enableParallelSearch(t, p)
	p.Health.RecordKeyResponse(a, "glm-5.3", config.KeyFingerprint("known"), time.Now().Add(-time.Minute), time.Second)
	p.Health.RecordKeyResponse(b, "glm-5.3", config.KeyFingerprint(""), time.Now().Add(-time.Minute), 0)
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Routing.RequestStartTimeoutSeconds = 2
		c.Routing.ResponseStartTimeoutSeconds = 4
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	w := exactRequest(p, "openai", parallelBody)
	if w.Code != 200 || calls.Load() != 2 || time.Since(started) > 1500*time.Millisecond {
		t.Fatalf("proven rate-limited key waited behind a silent failed endpoint: status=%d calls=%d elapsed=%s", w.Code, calls.Load(), time.Since(started))
	}
}

func TestParallelRateRecoveryStopsAtPerCycleCap(t *testing.T) {
	var calls atomic.Int32
	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(429)
		io.WriteString(w, `{"error":{"message":"too many requests"}}`)
	}))
	defer limited.Close()
	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer silent.Close()
	a := &config.Upstream{ID: "limited", Enabled: true, BaseURL: limited.URL, AuthMode: "none", Models: []string{"glm-5.3"}}
	b := &config.Upstream{ID: "silent", Enabled: true, BaseURL: silent.URL, AuthMode: "none", Models: []string{"glm-5.3"}}
	p := protocolGateway(t, a, b)
	enableParallelSearch(t, p)
	p.Health.RecordKeyResponse(a, "glm-5.3", config.KeyFingerprint(""), time.Now().Add(-time.Minute), time.Second)
	p.Health.RecordKeyResponse(b, "glm-5.3", config.KeyFingerprint(""), time.Now().Add(-time.Minute), 0)
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Routing.ResponseStartTimeoutSeconds = 4
		c.Routing.RequestStartTimeoutSeconds = 1
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := exactRequest(p, "openai", parallelBody)
	if w.Code != 504 || calls.Load() != 1+maxParallelRateRecoveries {
		t.Fatal("rate recovery exceeded its cap or routing deadline", w.Code, calls.Load())
	}
}

func TestParallelRateRecoveryHonorsConcurrentCooldownExtension(t *testing.T) {
	var calls atomic.Int32
	first := make(chan struct{})
	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(429)
			io.WriteString(w, `{"error":{"message":"too many requests"}}`)
			close(first)
			return
		}
		io.WriteString(w, parallelReply)
	}))
	defer limited.Close()
	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer silent.Close()
	a := &config.Upstream{ID: "limited", Enabled: true, BaseURL: limited.URL, AuthMode: "swap", APIKeys: []string{"known"}, Models: []string{"glm-5.3"}}
	b := &config.Upstream{ID: "silent", Enabled: true, BaseURL: silent.URL, AuthMode: "none", Models: []string{"glm-5.3"}}
	p := protocolGateway(t, a, b)
	enableParallelSearch(t, p)
	p.Health.RecordKeyResponse(a, "glm-5.3", config.KeyFingerprint("known"), time.Now().Add(-time.Minute), time.Second)
	p.Health.RecordKeyResponse(b, "glm-5.3", config.KeyFingerprint(""), time.Now().Add(-time.Minute), 0)
	extended := make(chan struct{})
	go func() {
		defer close(extended)
		<-first
		time.Sleep(100 * time.Millisecond)
		p.markCredentialFailure(a, "known", "glm-5.3", rateFailure(429, `{"error":{"message":"too many requests"}}`, "1"))
	}()
	started := time.Now()
	w := exactRequest(p, "openai", parallelBody)
	<-extended
	if w.Code != 200 || calls.Load() != 2 || time.Since(started) < time.Second {
		t.Fatal("recovery ignored an extended cooldown", w.Code, calls.Load(), time.Since(started))
	}
}

func TestParallelRateRecoveryWaitingStopsOnClientCancellation(t *testing.T) {
	var calls atomic.Int32
	first := make(chan struct{})
	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		if calls.Add(1) == 1 {
			close(first)
		}
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(429)
		io.WriteString(w, `{"error":{"message":"too many requests"}}`)
	}))
	defer limited.Close()
	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer silent.Close()
	a := &config.Upstream{ID: "limited", Enabled: true, BaseURL: limited.URL, AuthMode: "none", Models: []string{"glm-5.3"}}
	b := &config.Upstream{ID: "silent", Enabled: true, BaseURL: silent.URL, AuthMode: "none", Models: []string{"glm-5.3"}}
	p := protocolGateway(t, a, b)
	enableParallelSearch(t, p)
	p.Health.RecordKeyResponse(a, "glm-5.3", config.KeyFingerprint(""), time.Now().Add(-time.Minute), time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-first
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(parallelBody)).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer client-key")
	r.Header.Set("X-Aisense-Routing", "exact")
	w := httptest.NewRecorder()
	started := time.Now()
	p.ServeOpenAI(w, r)
	if calls.Load() != 1 || w.Body.Len() != 0 || time.Since(started) > time.Second {
		t.Fatal("cancellation did not stop pending rate recovery", calls.Load(), w.Body.Len(), time.Since(started))
	}
}
