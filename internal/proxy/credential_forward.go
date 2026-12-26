package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"aisense/internal/config"
)

func credentialsUnavailable(typ string) *forwardResult {
	fr := conversionFailure(typ, 503, fmt.Errorf("no ready keys for this model (blocked, cooling down, or checking recovery)"))
	fr.cooling = true
	return fr
}

// One credential owns one lease across protocol/parameter adaptations and the
// complete stream. Failure evidence is recorded before releasing the lease,
// so a waiting request cannot race past a newly received Retry-After.
func (p *Proxy) forwardCredential(up *config.Upstream, typ, prefix string, r *http.Request, body []byte, capture *bytes.Buffer, w http.ResponseWriter, model, key string) (result *forwardResult, resultErr error) {
	release, wake, admitted := p.acquireCredential(up, key, model, requestTargetQueue(r))
	if !admitted {
		requestAttempts(r).waitFor(wake)
		return credentialsUnavailable(typ), nil
	}
	defer release()
	r = withProviderRateContext(r, up, key, model, true)
	history := &responseHistoryAttempt{p: p, r: r, up: up, typ: typ, model: model, key: key}
	r = r.WithContext(context.WithValue(r.Context(), responseHistoryKey{}, history))
	defer func() { history.finish(result, resultErr) }()
	observation := &keyResponseObservation{up: up, model: model, fingerprint: config.KeyFingerprint(key), attempted: time.Now()}
	if parent, ok := speculativeProbeParentFromContext(r.Context()); ok && parent != nil && parent.Err() == nil {
		observation.probe = true
	}
	r = r.WithContext(context.WithValue(r.Context(), keyResponseObservationKey{}, observation))
	defer func() { p.finishKeyResponse(r, observation, result, resultErr) }()
	recordCredentialSearch(r, up, model, key)
	attempt := p.applySchemeHeal(up)
	keyStart := time.Now()
	debugRec := debugCaptureFrom(r.Context())
	recordAttempt := func(target *config.Upstream, fr *forwardResult, err error, started time.Time) {
		if debugRec == nil {
			return
		}
		var captured []byte
		if capture != nil {
			captured = capture.Bytes()
		}
		id := ""
		if target != nil {
			id = target.ID
		}
		recordDebugAttempt(debugRec, id, typ, model, started, time.Now(), fr, err, captured)
	}
	attemptStart := time.Now()
	fr, err := p.forwardOnceWithKey(attempt, typ, prefix, r, body, capture, w, key)
	recordAttempt(attempt, fr, err, attemptStart)
	if err != nil && schemeMismatchError(err) {
		if healed := p.healSchemeAttempt(attempt); healed != nil {
			p.trace(r, "transport.scheme_heal", map[string]any{"upstream_id": up.ID, "base_url": healed.BaseURL})
			healStart := time.Now()
			fr2, err2 := p.forwardOnceWithKey(healed, typ, prefix, r, body, capture, w, key)
			recordAttempt(healed, fr2, err2, healStart)
			if err2 == nil {
				fr, err, attempt = fr2, nil, healed
			}
		}
	}
	for compatibility := 0; compatibility < 2 && err == nil && r.Context().Err() == nil && !tierExpired(r) && !upstreamStartExpired(r); compatibility++ {
		prepared := p.prepareImplicitOutputBudget(attempt, typ, body, key)
		_, renamed := p.completionTokensRequired.Load(tierEffortKey(attempt, model))
		if !renamed && completionTokensRetry(fr, prepared) {
			p.completionTokensRequired.Store(tierEffortKey(attempt, model), true)
			p.trace(r, "request.max_tokens_retry", map[string]any{"upstream_id": up.ID, "model": model})
		} else if limit, affordable, ok := implicitOutputBudgetRetry(fr, body); ok && authMode(attempt) != "passthrough" {
			p.implicitOutputBudgets.Store(budgetKey(attempt, model, key), outputBudget{limit: limit, expires: time.Now().Add(5 * time.Minute)})
			p.trace(r, "request.output_budget_retry", map[string]any{"upstream_id": up.ID, "model": model, "max_tokens": limit, "affordable_tokens": affordable})
		} else {
			break
		}
		if capture != nil {
			capture.Reset()
		}
		retryStart := time.Now()
		fr, err = p.forwardOnceWithKey(attempt, typ, prefix, r, body, capture, w, key)
		recordAttempt(attempt, fr, err, retryStart)
	}
	if fr != nil {
		fr.usedKey = key
	}
	if errors.Is(err, errProviderDeferred) {
		return credentialsUnavailable(typ), nil
	}
	if err == nil && r.Context().Value(parallelVisitKey{}) != nil && fr != nil && !fr.committed && fr.status >= 200 && fr.status < 300 {
		visit, _ := r.Context().Value(credentialVisitKey{}).(providerVisit)
		if err = validateSearchCompletionMode(fr.body, fr.header.Get("Content-Type"), []string{model, visit.model}, exactRequestedModel(r) != ""); err != nil {
			fr = nil
		}
	}
	if errors.Is(err, errEmptyCompletion) || errors.Is(err, errUnexpectedResponseModel) {
		if cacheErr := p.invalidateSuccessfulRoute(attempt, typ, model, keyStart, config.KeyFingerprint(key)); cacheErr != nil {
			p.trace(r, "cache.invalidate_error", map[string]any{"upstream_id": up.ID, "model": model})
		}
	}
	if err != nil {
		if r.Context().Err() == nil {
			if !errors.Is(err, errEmptyCompletion) && !errors.Is(err, errUnexpectedResponseModel) {
				p.observeUpstreamHealth(attempt, r, false)
			}
			requestAttempts(r).keyFailed(attempt, model, key)
			requestAttempts(r).retryAfter(time.Now())
		}
		return fr, err
	}
	if err := r.Context().Err(); err != nil {
		if fr.committed {
			fr.streamFailed = true
			return fr, nil
		}
		return nil, err
	}
	if fr.invalidAnswer {
		requestAttempts(r).markEndpointInvalid(attempt)
		if err := p.invalidateSuccessfulRoute(attempt, typ, model, keyStart, config.KeyFingerprint(key)); err != nil {
			p.trace(r, "cache.invalidate_error", map[string]any{"upstream_id": up.ID, "model": model})
		}
	}
	if fr.localFailure || fr.committed && fr.streamFailed {
		if fr.protocolUnsupported {
			requestAttempts(r).exhaustCredential(attempt, model, key)
		}
		return fr, nil
	}
	if fr.status >= 200 && fr.status < 300 {
		fr.startGuard.accept()
		// clearCredentialRateLimit/currentUpstream match the live pool state by
		// keyPoolIdentity (BaseURL included); attempt's BaseURL differs from
		// the live config's under an active scheme heal, so that check must use
		// up, the unhealed snapshot, or it silently becomes a no-op. attempt is
		// still correct for RecordPerformance: it should learn the latency of
		// the endpoint actually reached.
		p.clearCredentialRateLimit(up, key, model, keyStart)
		p.observeUpstreamHealth(attempt, r, true)
		if p.Health != nil && p.currentUpstream(up) != nil {
			start, action := fr.startGuard.performance()
			p.Health.RecordPerformance(attempt, model, start, action)
		}
		return fr, nil
	}
	if visionRejection(body, fr.evidence()) {
		fr.visionRejected = true
		return fr, nil
	}
	classifyCredentialIssue(attempt, fr)
	if temporaryRateLimit(fr) {
		requestAttempts(r).keyFailed(attempt, model, key)
	}
	if p.removeInvalidCredential(r, attempt, key, fr) {
		requestAttempts(r).exhaustCredential(attempt, model, key)
		return fr, nil
	}
	if retiredModel(fr) {
		// Same keyPoolIdentity gating as above: must key off up, not attempt.
		p.restRetiredModel(up, model)
		p.trace(r, "route.model_retired", map[string]any{"upstream_id": up.ID, "model": model, "cooldown_ms": retiredModelRest.Milliseconds()})
		return fr, nil
	}
	if modelAccessDenied(fr) && authMode(up) == "swap" {
		p.markModelCredentialFailure(up, key, model)
	}
	if nameRefused(fr) {
		requestAttempts(r).exhaustCredential(attempt, model, key)
		requestAttempts(r).refuseSearchAlias(attempt, model, key)
	}
	if modelDown(fr) || transientUpstreamFailure(fr) {
		requestAttempts(r).keyFailed(attempt, model, key)
		requestAttempts(r).retryAfter(time.Now())
	}
	if (retryableUpstreamFailure(fr) || credentialFailure(fr)) && !temporaryRateLimit(fr) && !modelAccessDenied(fr) && !nameRefused(fr) && !modelDown(fr) {
		p.observeUpstreamHealth(attempt, r, false)
	}
	if credentialFailure(fr) {
		// markCredentialFailure gates its state writes the same way; up keeps
		// them matching the live pool during a scheme heal.
		p.markCredentialFailure(up, key, model, fr)
	}
	return fr, nil
}
