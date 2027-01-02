package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aisense/internal/config"
)

func rateFailure(status int, body, retryAfter string) *forwardResult {
	return &forwardResult{status: status, body: []byte(body), header: http.Header{"Retry-After": []string{retryAfter}}}
}

func TestBigModel429SeparatesTemporaryRateLimitsFromAccountAndModelLimits(t *testing.T) {
	for _, tc := range []struct {
		code string
		kind credentialIssue
	}{
		{"1302", issueRate}, {"1305", issueRate},
		{"1113", issueQuota}, {"1308", issueQuota}, {"1310", issueQuota},
		{"1309", issueAccountAccess}, {"1313", issueAccountAccess}, {"1314", issueAccountAccess}, {"1315", issueAccountAccess},
		{"1316", issueQuota}, {"1317", issueQuota}, {"1318", issueQuota}, {"1319", issueQuota}, {"1320", issueQuota}, {"1321", issueQuota},
		{"1311", issueModelAccess},
	} {
		t.Run(tc.code, func(t *testing.T) {
			for _, code := range []string{tc.code, `"` + tc.code + `"`} {
				fr := rateFailure(429, `{"error":{"code":`+code+`}}`, "")
				classifyCredentialIssue(&config.Upstream{BaseURL: "https://open.bigmodel.cn/api/paas/v4"}, fr)
				if fr.credentialIssue != tc.kind || temporaryRateLimit(fr) != (tc.kind == issueRate) || modelAccessDenied(fr) != (tc.kind == issueModelAccess) {
					t.Fatalf("code %s: issue=%v rate=%v model_denied=%v", code, fr.credentialIssue, temporaryRateLimit(fr), modelAccessDenied(fr))
				}
				if tc.kind == issueAccountAccess {
					up := &config.Upstream{ID: "account", BaseURL: "https://open.bigmodel.cn/api/paas/v4", Enabled: true, AuthMode: "swap", APIKeys: []string{"key"}, Models: []string{"m"}}
					p := protocolGateway(t, up)
					p.markCredentialFailure(up, "key", "m", fr)
					if time.Until(p.nextCredentialReady(up, "m")) < 4*time.Minute {
						t.Fatal("an account restriction was treated as a short rate limit")
					}
				}
			}
		})
	}
	other := rateFailure(429, `{"error":{"code":"1113","message":"rate limit"}}`, "")
	classifyCredentialIssue(&config.Upstream{BaseURL: "https://another-provider.invalid"}, other)
	if other.credentialIssue != issueUnknown || !temporaryRateLimit(other) {
		t.Fatal("a vendor-specific numeric code leaked to a different provider")
	}
}

func TestTemporaryRateLimitIsScopedToKeyAndModelAndPreservesSuccess(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(429)
		io.WriteString(w, `{"error":{"message":"too many requests for this model"}}`)
	}))
	defer api.Close()
	up := &config.Upstream{ID: "rate", BaseURL: api.URL, Enabled: true, AuthMode: "swap", Models: []string{"glm-5.3-flash", "glm-5.3"}, APIKeys: []string{"limited"}}
	p := protocolGateway(t, up)
	p.setCachedUpstream("openai", "glm-5.3-flash", up, "limited", "glm-5.3-flash")
	p.Cfg.ObserveUpstreamHealth(up, true)
	before := *p.Cfg.Get().Upstreams[0].Health.LastSuccessAt
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	fr, err := p.forwardOnce(up, "openai", "/v1", r, []byte(`{"model":"glm-5.3-flash","messages":[]}`), nil, httptest.NewRecorder())
	if err != nil || fr.status != 429 || p.keyReady(up, "limited", "glm-5.3-flash") || !p.keyReady(up, "limited", "glm-5.3") {
		t.Fatalf("rate limit scope: fr=%+v err=%v", fr, err)
	}
	health := p.Cfg.Get().Upstreams[0].Health
	if health.Status != "available" || !health.LastSuccessAt.Equal(before) || len(p.successfulRouteEntries("openai", "glm-5.3-flash")) != 1 || p.Health.FailureRank(up, "glm-5.3") != 0 {
		t.Fatal("temporary throttling erased inference proof or downgraded another model")
	}
	if len(p.CachedUpstreams()) != 0 {
		t.Fatal("rate-limited credential was presented as currently working")
	}
	if !p.keyReady(up, "limited", "glm-5.3-flashx") {
		t.Fatal("a different model edition inherited the rate limit")
	}
}

func TestRateLimitWaitDoesNotConsumeLongRequestDeadline(t *testing.T) {
	up := &config.Upstream{ID: "rate", BaseURL: "https://provider.invalid", Enabled: true, AuthMode: "swap", APIKeys: []string{"key"}, Models: []string{"m"}}
	p := protocolGateway(t, up)
	fr := rateFailure(429, `{"error":{"message":"rate limit exceeded"}}`, "60")
	p.markCredentialFailure(up, "key", "m", fr)
	base := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	r := base.WithContext(context.WithValue(base.Context(), requestStartDeadlineKey{}, time.Now().Add(120*time.Second)))
	summary := &attemptSummary{}
	p.scheduleCredentialRetry(r, up, "m", summary)
	if !summary.retryAt.IsZero() {
		t.Fatalf("a 60s recovery wait was scheduled despite the short recovery policy: %s", summary.retryAt)
	}
	short := base.WithContext(context.WithValue(base.Context(), requestStartDeadlineKey{}, time.Now().Add(30*time.Second)))
	noTime := &attemptSummary{}
	p.scheduleCredentialRetry(short, up, "m", noTime)
	if !noTime.retryAt.IsZero() {
		t.Fatal("scheduled a reset beyond the request's startup deadline")
	}
}

func TestSpentBigModelBalanceIsNotRetriedAsTemporary429(t *testing.T) {
	up := &config.Upstream{ID: "spent", BaseURL: "https://open.bigmodel.cn/api/paas/v4", Enabled: true, AuthMode: "swap", APIKeys: []string{"key"}, Models: []string{"glm-5.3-flash", "glm-5.3"}}
	p := protocolGateway(t, up)
	fr := rateFailure(429, `{"error":{"code":"1113"}}`, "")
	classifyCredentialIssue(up, fr)
	p.markCredentialFailure(up, "key", "glm-5.3-flash", fr)
	if p.keyReady(up, "key", "glm-5.3-flash") || p.keyReady(up, "key", "glm-5.3") || temporaryRateLimit(fr) || upstreamFailureReason(fr) != "quota exhausted" {
		t.Fatal("spent balance became a short model-only throttle")
	}
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	r = r.WithContext(context.WithValue(r.Context(), requestStartDeadlineKey{}, time.Now().Add(120*time.Second)))
	summary := &attemptSummary{}
	p.scheduleCredentialRetry(r, up, "glm-5.3-flash", summary)
	if !summary.retryAt.IsZero() || len(p.Cfg.Get().Upstreams[0].APIKeys) != 1 {
		t.Fatal("an exhausted account was cycled or its key removed")
	}
}

func TestRateLimitBackoffGrowsHonorsHeadersAndResetsAfterSuccess(t *testing.T) {
	up := &config.Upstream{ID: "rate", BaseURL: "https://provider.invalid", Enabled: true, AuthMode: "swap", APIKeys: []string{"key"}, Models: []string{"m"}}
	p := protocolGateway(t, up)
	for _, seconds := range []int{15, 30, 60, 60, 60, 60} {
		p.markCredentialFailure(up, "key", "m", rateFailure(429, `{"error":{"message":"rate limited"}}`, ""))
		when := p.nextCredentialReady(up, "m")
		if left := time.Until(when); left < time.Duration(seconds)*time.Second-100*time.Millisecond || left > time.Duration(seconds)*time.Second*11/10+100*time.Millisecond {
			t.Fatalf("unexpected backoff for %ds: %s", seconds, left)
		}
	}
	p.markCredentialFailure(up, "key", "m", rateFailure(429, `{"error":{"message":"rate limited"}}`, "60"))
	until := p.nextCredentialReady(up, "m")
	p.markCredentialFailure(up, "key", "m", rateFailure(429, `{"error":{"message":"rate limited"}}`, "1"))
	if p.nextCredentialReady(up, "m").Before(until) {
		t.Fatal("a later response shortened the provider's requested pause")
	}
	// A success after the reset can restore normal readiness. A response
	// received before that reset must not erase the advertised quiet window.
	p.upstreamKeyMu.Lock()
	state := p.upstreamKeys[up.ID]
	rest := state.rateLimits[rateModelKey("m", "key")]
	rest.until = time.Now().Add(-time.Second)
	state.rateLimits[rateModelKey("m", "key")] = rest
	p.upstreamKeyMu.Unlock()
	p.clearCredentialRateLimit(up, "key", "m", time.Now())
	if !p.keyReady(up, "key", "m") {
		t.Fatal("success did not clear an older rate limit")
	}
	p.markCredentialFailure(up, "key", "m", rateFailure(429, `{"error":{"message":"rate limited"}}`, ""))
	if delay := time.Until(p.nextCredentialReady(up, "m")); delay < 14*time.Second || delay > 17*time.Second {
		t.Fatal("success retained old rate-limit strikes")
	}
}

func TestLateSuccessCannotClearNewerRateLimit(t *testing.T) {
	up := &config.Upstream{ID: "rate", BaseURL: "https://provider.invalid", Enabled: true, AuthMode: "swap", APIKeys: []string{"key"}, Models: []string{"m"}}
	p := protocolGateway(t, up)
	started := time.Now().Add(-time.Second)
	p.markCredentialFailure(up, "key", "m", rateFailure(429, `{"error":{"message":"rate limit"}}`, "60"))
	p.clearCredentialRateLimit(up, "key", "m", started)
	if p.keyReady(up, "key", "m") {
		t.Fatal("an older in-flight success erased a newer Retry-After")
	}
}

func TestRateLimitStateIsBoundedAndEndpointEditsDoNotInheritIt(t *testing.T) {
	up := &config.Upstream{ID: "rate", BaseURL: "https://provider.invalid", Enabled: true, AuthMode: "swap", APIKeys: []string{"key"}, Models: []string{"*"}}
	p := protocolGateway(t, up)
	for i := 0; i < 520; i++ {
		p.markCredentialFailure(up, "key", fmt.Sprintf("m%d", i), rateFailure(429, `{"error":{"message":"rate limit"}}`, "60"))
	}
	if len(p.upstreamKeys[up.ID].rateLimits) > 512 {
		t.Fatal("speculative model names grew unbounded rate state")
	}
	p.Cfg.Update(func(c *config.Config) error { c.Upstreams[0].BaseURL = "https://edited.invalid"; return nil })
	if !p.keyReady(p.Cfg.Get().Upstreams[0], "key", "m0") {
		t.Fatal("endpoint edit inherited the old endpoint's throttle")
	}
}

func TestTranslatedRateLimitUsesOriginalRetryAfter(t *testing.T) {
	up := &config.Upstream{ID: "rate", BaseURL: "https://provider.invalid", Enabled: true, AuthMode: "swap", APIKeys: []string{"key"}, Models: []string{"m"}}
	p := protocolGateway(t, up)
	fr := rateFailure(429, `{"type":"error","error":{"type":"rate_limit_error","message":"rate limit"}}`, "")
	fr.upstreamEvidence = &upstreamEvidence{Status: 429, Header: http.Header{"Retry-After": []string{"60"}}, Body: []byte(`{"error":{"message":"rate limit"}}`)}
	p.markCredentialFailure(up, "key", "m", fr)
	if time.Until(p.nextCredentialReady(up, "m")) < 59*time.Second {
		t.Fatal("cross-format conversion lost the upstream Retry-After")
	}
}

func TestRateLimitNeverOverridesNamedParameterDiagnostics(t *testing.T) {
	fr := rateFailure(429, `{"error":{"message":"Unknown parameter: rate_limit","code":"1302"}}`, "")
	classifyCredentialIssue(&config.Upstream{BaseURL: "https://open.bigmodel.cn"}, fr)
	if temporaryRateLimit(fr) || credentialFailure(fr) || !strings.Contains(upstreamFailureReason(fr), "request refused") {
		t.Fatal("a parameter diagnostic was misread as a provider throttle")
	}
}

func TestTierRateLimitOnOneModelDoesNotDemoteAnotherModelOnSameProvider(t *testing.T) {
	models := []string{"glm-5.3-flash", "mimo-v2.5"}
	var first, second string
	var working, fallback atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if model := modelOf(r); model == first {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(429)
			io.WriteString(w, `{"error":{"message":"rate limit for this model"}}`)
			return
		} else if model != second {
			t.Errorf("unexpected model %q", model)
		}
		working.Add(1)
		io.WriteString(w, okCompletion)
	}))
	defer api.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallback.Add(1)
		io.WriteString(w, okCompletion)
	}))
	defer other.Close()
	known := &config.Upstream{ID: "known", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: models, Priority: 0}
	unknown := &config.Upstream{ID: "other", Enabled: true, AuthMode: "none", BaseURL: other.URL, Models: models, Priority: 100}
	p := tierGateway(t, api.URL, models)
	p.Cfg.Update(func(c *config.Config) error { c.Upstreams = []*config.Upstream{known, unknown}; return nil })
	order := p.tierWalk("auto-best", p.Cfg.Get().APIKeys[0])
	if len(order) != 2 {
		t.Fatalf("tier order: %v", order)
	}
	first, second = order[0], order[1]
	p.setCachedUpstream("openai", first, known, "", first)
	p.setCachedUpstream("openai", second, known, "", second)
	p.setCachedUpstream("openai", second, unknown, "", second)
	res := tierRequest(p, "auto-best")
	if res.Code != 200 || working.Load() != 1 || fallback.Load() != 0 {
		t.Fatalf("model-local throttling demoted an unrelated ready route: status=%d working=%d fallback=%d", res.Code, working.Load(), fallback.Load())
	}
}

func TestRepeatedRateLimitsDoNotShrinkBackoffToShortAdvertisedDelay(t *testing.T) {
	up := &config.Upstream{ID: "rate", BaseURL: "https://provider.invalid", Enabled: true, AuthMode: "swap", APIKeys: []string{"key"}, Models: []string{"m"}}
	p := protocolGateway(t, up)

	// First 429 honors a short provider-advertised Retry-After.
	p.markCredentialFailure(up, "key", "m", rateFailure(429, `{"error":{"message":"Provider busy, retry later"}}`, "5"))
	first := time.Until(p.nextCredentialReady(up, "m"))
	if first < 4*time.Second || first > 6*time.Second {
		t.Fatalf("first strike should honor short Retry-After (~5s), got %s", first)
	}

	// Simulate the short pause expiring, then another 429 arriving with a short
	// Retry-After again (no intervening success): strike backoff (30s, then 60s)
	// must apply rather than hammering every 5s indefinitely.
	p.upstreamKeyMu.Lock()
	state := p.upstreamKeys[up.ID]
	rest := state.rateLimits[rateModelKey("m", "key")]
	rest.until = time.Now().Add(-time.Second)
	state.rateLimits[rateModelKey("m", "key")] = rest
	p.upstreamKeyMu.Unlock()

	p.markCredentialFailure(up, "key", "m", rateFailure(429, `{"error":{"message":"Provider busy, retry later"}}`, "5"))
	second := time.Until(p.nextCredentialReady(up, "m"))
	if second < 29*time.Second || second > 32*time.Second {
		t.Fatalf("second consecutive 429 should back off to >=30s despite short Retry-After, got %s", second)
	}

	// A larger advertised delay on a repeated strike is still respected.
	p.markCredentialFailure(up, "key", "m", rateFailure(429, `{"error":{"message":"Provider busy, retry later"}}`, "90"))
	third := time.Until(p.nextCredentialReady(up, "m"))
	if third < 89*time.Second || third > 92*time.Second {
		t.Fatalf("larger Retry-After on repeated strike should still be honored (~90s), got %s", third)
	}
}

func TestKeyWideEscalationInheritsStrikesAndStaysKeyWide(t *testing.T) {
	up := &config.Upstream{ID: "rate", BaseURL: "https://provider.invalid", Enabled: true, AuthMode: "swap", APIKeys: []string{"key"}, Models: []string{"m1", "m2", "m3"}}
	p := protocolGateway(t, up)

	// Model 1 hits 429 with a short Retry-After (5s); model 2 hits 429 right
	// afterward on the same key -> escalates key-wide and inherits strike >= 1,
	// so backoff must be >= 30s rather than resetting to 5s.
	p.markCredentialFailure(up, "key", "m1", rateFailure(429, `{"error":{"message":"Provider busy, retry later"}}`, "5"))
	p.markCredentialFailure(up, "key", "m2", rateFailure(429, `{"error":{"message":"Provider busy, retry later"}}`, "5"))
	if p.keyReady(up, "key", "m3") {
		t.Fatal("unrelated model remained ready after key-wide escalation")
	}
	if left := time.Until(p.nextCredentialReady(up, "m3")); left < 29*time.Second || left > 32*time.Second {
		t.Fatalf("key-wide escalation should inherit strike backoff (>=30s), got %s", left)
	}

	// Simulate the key-wide pause expiring with no intervening success. A
	// single 429 on m1 must immediately stay key-wide (blocking m2 and m3) and
	// advance to 60s backoff without needing a second model to fail again.
	p.upstreamKeyMu.Lock()
	state := p.upstreamKeys[up.ID]
	global := state.rateLimits[rateModelKey("", "key")]
	global.until = time.Now().Add(-time.Second)
	state.rateLimits[rateModelKey("", "key")] = global
	m1 := state.rateLimits[rateModelKey("m1", "key")]
	m1.until = time.Now().Add(-time.Second)
	state.rateLimits[rateModelKey("m1", "key")] = m1
	p.upstreamKeyMu.Unlock()

	p.markCredentialFailure(up, "key", "m1", rateFailure(429, `{"error":{"message":"Provider busy, retry later"}}`, "5"))
	if p.keyReady(up, "key", "m2") || p.keyReady(up, "key", "m3") {
		t.Fatal("subsequent 429 on an already-escalated key failed to stay key-wide")
	}
	if left := time.Until(p.nextCredentialReady(up, "m2")); left < 59*time.Second || left > 62*time.Second {
		t.Fatalf("subsequent key-wide 429 should advance to 60s backoff, got %s", left)
	}
}

func TestRepeatedQuotaFailuresEscalateCooldownAndResetOnSuccess(t *testing.T) {
	p, m := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{{
			ID: "up-melon", Enabled: true, Type: "openai", BaseURL: "https://melon.invalid",
			Models: []string{"gpt-6-luna-bonus"}, AuthMode: "swap", APIKeys: []string{"spent-key"},
		}}
	})
	up := m.Get().Upstreams[0]

	p.markUpstreamKeyFailure(up, "spent-key", http.StatusForbidden, nil)
	first := time.Until(p.upstreamKeys[up.ID].cooldown["spent-key"])
	if first < 4*time.Minute || first > 6*time.Minute {
		t.Fatalf("first quota failure cooldown=%s, want ~5m", first)
	}

	p.markUpstreamKeyFailure(up, "spent-key", http.StatusForbidden, nil)
	second := time.Until(p.upstreamKeys[up.ID].cooldown["spent-key"])
	if second < 9*time.Minute || second > 11*time.Minute {
		t.Fatalf("second consecutive quota failure cooldown=%s, want ~10m", second)
	}

	p.markUpstreamKeyFailure(up, "spent-key", http.StatusPaymentRequired, nil)
	third := time.Until(p.upstreamKeys[up.ID].cooldown["spent-key"])
	if third < 19*time.Minute || third > 21*time.Minute {
		t.Fatalf("third consecutive quota failure cooldown=%s, want ~20m", third)
	}

	// Recovery clears strikes back to the initial 5m cooldown.
	p.clearCredentialRateLimit(up, "spent-key", "gpt-6-luna-bonus", time.Now())
	p.upstreamKeys[up.ID].cooldown["spent-key"] = time.Time{}
	p.markUpstreamKeyFailure(up, "spent-key", http.StatusForbidden, nil)
	afterRecovery := time.Until(p.upstreamKeys[up.ID].cooldown["spent-key"])
	if afterRecovery < 4*time.Minute || afterRecovery > 6*time.Minute {
		t.Fatalf("cooldown after recovery=%s, want reset to ~5m", afterRecovery)
	}
}
