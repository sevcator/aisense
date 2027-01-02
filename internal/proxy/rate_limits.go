package proxy

import (
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"time"

	"aisense/internal/config"
	"aisense/internal/modelalias"
	"aisense/internal/upstreamerror"
)

type credentialIssue uint8

const (
	issueUnknown credentialIssue = iota
	issueRate
	issueQuota
	issueModelAccess
	issueAccountAccess
)

type rateLimitRest struct {
	until       time.Time
	observedAt  time.Time
	strikes     int
	serialUntil time.Time
}

func rateModelKey(model, key string) modelCredential {
	return modelCredential{modelalias.FamilyKey(model), key}
}

func requestRateKey(up *config.Upstream, model string) string {
	return up.ID + "|" + up.RoutingIdentity() + "|" + modelalias.FamilyKey(model)
}

// BigModel uses HTTP 429 for both temporary throttling and terminal account
// conditions. Scope the documented codes to the actual provider, not messages
// that might contain a client-controlled number or another vendor's code.
func classifyCredentialIssue(up *config.Upstream, fr *forwardResult) {
	if fr == nil || fr.localFailure || fr.cooling || fr.status != http.StatusTooManyRequests || upstreamerror.NamesTheMistake(fr.evidence()) {
		return
	}
	u, err := url.Parse(up.BaseURL)
	if err == nil && (strings.EqualFold(u.Hostname(), "open.bigmodel.cn") || strings.EqualFold(u.Hostname(), "api.z.ai")) {
		switch upstreamerror.ErrorCode(fr.evidence()) {
		case "1302", "1305":
			fr.credentialIssue = issueRate
		case "1113", "1308", "1310", "1316", "1317", "1318", "1319", "1320", "1321":
			fr.credentialIssue = issueQuota
		case "1311":
			fr.credentialIssue = issueModelAccess
		case "1309", "1313", "1314", "1315":
			fr.credentialIssue = issueAccountAccess
		}
	}
}

func temporaryRateLimit(fr *forwardResult) bool {
	if fr == nil || fr.localFailure || fr.cooling || fr.committed || upstreamerror.NamesTheMistake(fr.evidence()) {
		return false
	}
	text := upstreamerror.ErrorText(fr.evidence())
	if fr.credentialIssue != issueUnknown {
		return fr.credentialIssue == issueRate
	}
	if upstreamerror.AuthenticationEvidence(fr.status, text) || upstreamerror.QuotaEvidence(fr.status, text) {
		return false
	}
	return upstreamerror.RateLimitEvidence(fr.status, text)
}

func (p *Proxy) markCredentialFailure(up *config.Upstream, key, model string, fr *forwardResult) {
	header := fr.header
	if fr.upstreamEvidence != nil {
		header = fr.upstreamEvidence.Header
	}
	if !temporaryRateLimit(fr) {
		status := fr.status
		if fr.credentialIssue == issueQuota || upstreamerror.QuotaEvidence(status, upstreamerror.ErrorText(fr.evidence())) {
			status = http.StatusPaymentRequired
		} else if fr.credentialIssue == issueAccountAccess {
			status = http.StatusForbidden
		}
		p.markUpstreamKeyFailure(up, key, status, header)
		return
	}
	p.upstreamKeyMu.Lock()
	defer p.upstreamKeyMu.Unlock()
	if !p.keyPoolSnapshotCurrent(up) {
		return
	}
	state := p.keyStateLocked(up)
	if state.rateLimits == nil {
		state.rateLimits = map[modelCredential]rateLimitRest{}
	}
	now := time.Now()
	for identity, rest := range state.rateLimits {
		if now.Sub(rest.until) > 5*time.Minute && !rest.serialUntil.After(now) {
			delete(state.rateLimits, identity)
		}
	}
	identity := rateModelKey(model, key)
	text := upstreamerror.ErrorText(fr.evidence())
	escalateKeyWide := rateIsKeyWide(header, text, model)
	inheritedStrikes := 0
	if !escalateKeyWide && identity.model != "" {
		// If this key already escalated to a key-wide throttle within the last
		// 5 minutes (with no intervening success clearing it), keep subsequent
		// 429s key-wide immediately instead of probing a second model first.
		if global := state.rateLimits[rateModelKey("", key)]; global.strikes > 0 && now.Sub(global.until) <= 5*time.Minute {
			escalateKeyWide = true
		}
	}
	if !escalateKeyWide && identity.model != "" {
		// If two distinct models on the same key hit HTTP 429 within 30s,
		// treat the rate limit as key-wide so auto-best stops hammering every
		// remaining model on the same throttled credential.
		for other, otherRest := range state.rateLimits {
			if other.key == key && other.model != "" && other.model != identity.model &&
				otherRest.until.After(now) && now.Sub(otherRest.observedAt) <= 30*time.Second {
				escalateKeyWide = true
				inheritedStrikes = max(inheritedStrikes, otherRest.strikes)
				break
			}
		}
	}
	if escalateKeyWide {
		identity = rateModelKey("", key)
	}
	rest := state.rateLimits[identity]
	// Old bursts do not keep increasing a later independent request's rest.
	if time.Since(rest.until) > 5*time.Minute {
		rest.strikes = 0
	}
	if inheritedStrikes > rest.strikes {
		rest.strikes = inheritedStrikes
	}
	delay := min(time.Minute, 15*time.Second*time.Duration(1<<min(rest.strikes, 3)))
	if advertised, ok := providerRateDelay(header, fr.evidence(), text, now); ok {
		if rest.strikes > 0 {
			// A short or stale Retry-After/X-RateLimit-Reset on repeated 429s
			// without an intervening success must not defeat strike backoff.
			delay = max(delay, advertised)
		} else {
			delay = max(250*time.Millisecond, advertised)
		}
	} else {
		delay = max(delay, upstreamerror.RateLimitWindow(text))
		// Independent callers should not all retry at the same instant.
		delay += time.Duration(rand.Int64N(int64(delay/10) + 1))
	}
	rest.until = maxTime(rest.until, now.Add(delay))
	rest.observedAt = now
	// A successful recovery must not immediately reopen a burst on a key that
	// just throttled. Preserve one-at-a-time recovery for a quiet interval.
	rest.serialUntil = now.Add(5 * time.Minute)
	rest.strikes = min(rest.strikes+1, 5)
	if _, exists := state.rateLimits[identity]; exists || len(state.rateLimits) < 512 {
		state.rateLimits[identity] = rest
	} else {
		// Bound speculative model state without letting probes or another
		// untracked model bypass a known provider window.
		state.rateOverflowUntil = maxTime(state.rateOverflowUntil, rest.until)
	}
}

func (p *Proxy) clearCredentialRateLimit(up *config.Upstream, key, model string, started time.Time) {
	p.upstreamKeyMu.Lock()
	defer p.upstreamKeyMu.Unlock()
	if state := p.upstreamKeys[up.ID]; state != nil && state.identity == keyPoolIdentity(up) {
		delete(state.cooldownStrikes, key)
		for _, identity := range []modelCredential{rateModelKey(model, key), rateModelKey("", key)} {
			if !state.rateLimits[identity].observedAt.After(started) {
				rest := state.rateLimits[identity]
				if rest.until.After(time.Now()) {
					continue
				}
				if rest.serialUntil.After(time.Now()) {
					rest.until, rest.strikes = time.Time{}, 0
					state.rateLimits[identity] = rest
				} else {
					delete(state.rateLimits, identity)
				}
			}
		}
	}
}

// A transient rate limit may need a full 30-60 second window. Keep searching
// other routes first, then await its reset if the startup deadline permits it.
// Authentication, exhausted credit and model-access rests keep the short wait
// policy; they are not transient rate limits.
func (p *Proxy) scheduleCredentialRetry(r *http.Request, up *config.Upstream, model string, summary *attemptSummary) {
	p.waitForCredentialRelease(up, model, summary)
	when, rateLimited := p.nextCredentialReadinessFor(up, model, func(key string) bool {
		return !summary.credentialExhausted(up, model, key)
	})
	if when.IsZero() {
		return
	}
	if !automaticRecoveryFits(r, when) {
		return
	}
	if rateLimited {
		if deadline, ok := r.Context().Value(requestStartDeadlineKey{}).(time.Time); ok && when.Before(deadline) {
			summary.retryAfter(when)
			return
		}
	}
	if time.Until(when) <= 15*time.Second {
		summary.retryAfter(when)
	}
}
