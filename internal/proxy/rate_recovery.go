package proxy

import (
	"net/http"
	"time"
)

const maxParallelRateRecoveries = 2

// A proven key can become usable before a long failing catalog finishes its
// first pass. Retry it only after a newly observed temporary rate limit resets,
// within the existing request deadline and the key's original startup allowance.
func (p *Proxy) rateRecoveryWhen(r *http.Request, visit providerVisit, since time.Time) (time.Time, bool) {
	if !visit.pinned || visit.rawModel == "" || p.Health == nil {
		return time.Time{}, false
	}
	up := p.currentUpstream(visit.up)
	if up == nil || !credentialAllowed(up, visit.key, visit.rawModel) {
		return time.Time{}, false
	}
	history := p.Health.KeyHitchance(up, visit.rawModel, visit.fingerprint)
	if history.SuccessfulSamples == 0 || history.AverageMS == nil {
		return time.Time{}, false
	}
	now := time.Now()
	p.upstreamKeyMu.Lock()
	state := p.upstreamKeys[up.ID]
	if state == nil || state.identity != keyPoolIdentity(up) {
		p.upstreamKeyMu.Unlock()
		return time.Time{}, false
	}
	rest := rateRestFor(state, visit.rawModel, visit.key)
	blocked := state.cooldown[visit.key].After(now) || modelCredentialRest(state, up, visit.key, visit.rawModel).After(now) || state.retiredModels[rateModelKey(visit.rawModel, "").model].After(now)
	p.upstreamKeyMu.Unlock()
	if blocked || rest.observedAt.IsZero() || rest.observedAt.Before(since) || rest.until.IsZero() {
		return time.Time{}, false
	}
	deadline, bounded := r.Context().Value(requestStartDeadlineKey{}).(time.Time)
	if clientDeadline, ok := r.Context().Deadline(); ok && (!bounded || clientDeadline.Before(deadline)) {
		deadline, bounded = clientDeadline, true
	}
	when := maxTime(now, rest.until)
	if !bounded || !when.Before(deadline) || !automaticRecoveryFits(r, when) {
		return time.Time{}, false
	}
	return when, true
}

func (p *Proxy) rateRecoveryJob(r *http.Request, job parallelJob, allowance *providerAllowance) (parallelJob, bool) {
	if job.recoveries >= maxParallelRateRecoveries || allowance == nil || allowance.expired() {
		return parallelJob{}, false
	}
	when, ok := p.rateRecoveryWhen(r, job.visit, job.startedAt)
	if !ok {
		return parallelJob{}, false
	}
	job.done, job.notBefore, job.startedAt = false, when, time.Time{}
	job.recoveries++
	job.proven, job.visit.recovering = true, true
	job.visit.chance = p.Health.KeyHitchance(job.visit.up, job.visit.rawModel, job.visit.fingerprint)
	// Pin the same raw spelling while allowing this explicit recovery to reuse
	// the credential already searched in this cycle. Alias refusals, removals,
	// blocks and cooldowns still pass through the normal admission checks.
	job.visit.pass = &credentialPass{selected: map[string]string{job.visit.rawModel: job.visit.key}}
	return job, true
}
