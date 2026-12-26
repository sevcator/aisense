package proxy

import (
	"context"
	"net/http"

	"aisense/internal/config"
	"aisense/internal/routehealth"
)

type credentialStage uint8

const (
	allCredentials credentialStage = iota
	verifiedCredentials
	unverifiedCredentials
)

func (s credentialStage) String() string {
	switch s {
	case verifiedCredentials:
		return "verified"
	case unverifiedCredentials:
		return "unverified"
	default:
		return "all"
	}
}

type providerVisit struct {
	up          *config.Upstream
	stage       credentialStage
	proofs      map[requestCredential]bool
	pass        *credentialPass
	model       string
	pinned      bool
	ready       bool
	recovering  bool
	key         string
	fingerprint string
	keyIndex    int
	chance      routehealth.Hitchance
	rawModel    string
	variantRank int
	stemRank    int
	history     routeHistory
}

// Compatibility repairs inside one visit retain the selected credential.
// Later endpoint rounds select a different untested credential for each raw
// model, without retrying an account twice in the same search cycle.
type credentialPass struct{ selected map[string]string }

type credentialVisitKey struct{}

func (v providerVisit) verified(up *config.Upstream, model, key string) bool {
	identity := credentialAttempt(up, model, key)
	if v.proofs[identity] {
		return true
	}
	identity.model = "" // Older successes did not record an exact raw spelling.
	if v.proofs[identity] {
		return true
	}
	identity.fingerprint = "" // Legacy provider proofs without a stored key.
	return v.proofs[identity]
}

func (v providerVisit) allows(up *config.Upstream, model, key string) bool {
	if v.pinned {
		return key == v.key
	}
	return v.stage == allCredentials || v.verified(up, model, key) == (v.stage == verifiedCredentials)
}

func upstreamCredentials(up *config.Upstream) []string {
	if authMode(up) != "swap" {
		return []string{""}
	}
	return config.NormalizeAPIKeys(up.APIKeys)
}

func (p *Proxy) filterVisitCredentials(r *http.Request, up *config.Upstream, model string, keys []string) []string {
	visit, exists := r.Context().Value(credentialVisitKey{}).(providerVisit)
	if !exists {
		return keys
	}
	out := keys[:0]
	for _, key := range keys {
		if requestAttempts(r).credentialRetriesExhausted(up, model, key) {
			continue
		}
		if !visit.allows(up, model, key) {
			continue
		}
		if !requestAttempts(r).searchAliasAllowed(up, visit.model, model, key) {
			continue
		}
		if visit.pass != nil {
			if selected, pinned := visit.pass.selected[model]; pinned {
				if selected != key {
					continue
				}
			} else if requestAttempts(r).credentialSearched(up, model, key) {
				continue
			}
		}
		out = append(out, key)
	}
	return out
}

func recordCredentialSearch(r *http.Request, up *config.Upstream, model, key string) {
	requestAttempts(r).markCredentialSearched(up, model, key)
	if visit, ok := r.Context().Value(credentialVisitKey{}).(providerVisit); ok {
		requestAttempts(r).recordSearchAlias(up, visit.model, model, key)
		if visit.pass != nil {
			visit.pass.selected[model] = key
		}
	}
}

func (p *Proxy) visitRoutes(r *http.Request, up *config.Upstream, routes []string, summary *attemptSummary) []string {
	out := routes[:0]
	for _, raw := range routes {
		keys := p.filterVisitCredentials(r, up, raw, upstreamCredentials(up))
		ready := false
		eligible := false
		for _, key := range keys {
			if summary.credentialExhausted(up, raw, key) {
				continue
			}
			eligible = true
			if p.keyReady(up, key, raw, requestTargetQueue(r)) {
				ready = true
				break
			}
		}
		if ready {
			out = append(out, raw)
		} else if eligible {
			p.scheduleCredentialRetry(r, up, raw, summary)
		}
	}
	if visit, ok := r.Context().Value(credentialVisitKey{}).(providerVisit); ok && visit.pinned && p.Health != nil {
		out = orderKeyModelRoutes(out, visit.model, func(raw string) routehealth.Hitchance {
			return p.Health.KeyHitchance(up, raw, visit.fingerprint)
		})
	}
	return out
}

func withCredentialVisit(r *http.Request, visit providerVisit, model string) *http.Request {
	visit.model = model
	return r.WithContext(context.WithValue(r.Context(), credentialVisitKey{}, visit))
}

func (p *Proxy) modelSearchCandidates(r *http.Request, typ, model string, boost []string, ordered bool) []*config.Upstream {
	if visit, ok := r.Context().Value(parallelVisitKey{}).(providerVisit); ok {
		// The coordinator already ranked the complete catalog. Revalidate only
		// this worker's endpoint; rescanning it would advance global balancing
		// and repeat catalog/key/cache work for every parallel attempt.
		up := p.currentUpstream(visit.up)
		if up == nil {
			return nil
		}
		if !p.upstreamEligibleForRequest(r.Context(), up, model, true, boost) {
			return nil
		}
		return []*config.Upstream{up}
	}
	if ordered {
		return p.candidatesWithContext(r.Context(), typ, model, true, boost)
	}
	return p.eligibleCandidatesWithContext(r.Context(), typ, model, true, boost)
}
